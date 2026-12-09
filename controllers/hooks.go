package controllers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/scheduling"
)

const (
	requeueForHooks = 10 * time.Second
	hookUser        = 65532
)

// Jobs are only created in the hook namespaces (--hook-namespaces), where the Helm chart grants get, list, watch and create.

// hooksOf returns the hooks of group, or of the plan when group is empty.
func hooksOf(spec *patchv1alpha1.PatchPlanSpec, group string) *patchv1alpha1.HooksSpec {
	if group == "" {
		return spec.Hooks
	}
	return spec.Groups[group].Hooks
}

func findHookStatus(statuses []patchv1alpha1.HookStatus, group string, stage patchv1alpha1.HookStage, name string) *patchv1alpha1.HookStatus {
	for i := range statuses {
		if statuses[i].Group == group && statuses[i].Stage == stage && statuses[i].Name == name {
			return &statuses[i]
		}
	}
	return nil
}

// preHooksStarted reports whether a pre hook of the plan or of group has been started.
func preHooksStarted(status *patchv1alpha1.PatchPlanStatus, group string) bool {
	for _, h := range status.Hooks {
		if h.Stage == patchv1alpha1.HookPre && (h.Group == "" || h.Group == group) {
			return true
		}
	}
	return false
}

// preHookFailed reports whether a pre hook of group (the plan when empty) failed.
func preHookFailed(status *patchv1alpha1.PatchPlanStatus, group string) *patchv1alpha1.HookStatus {
	return failedHook(status.Hooks, group, patchv1alpha1.HookPre)
}

// failedHook returns the first hook of group and stage that failed, or nil.
func failedHook(statuses []patchv1alpha1.HookStatus, group string, stage patchv1alpha1.HookStage) *patchv1alpha1.HookStatus {
	for i, h := range statuses {
		if h.Stage == stage && h.Group == group && h.Phase == patchv1alpha1.HookFailed {
			return &statuses[i]
		}
	}
	return nil
}

// hookFailures is the number of groups stopped by a failed pre hook; failurePolicy counts each like
// a failed node. A failed plan pre hook fails the plan directly.
func hookFailures(status *patchv1alpha1.PatchPlanStatus) int {
	n := 0
	for _, h := range status.Hooks {
		if h.Group != "" && h.Stage == patchv1alpha1.HookPre && h.Phase == patchv1alpha1.HookFailed {
			n++
		}
	}
	return n
}

// stoppedNodes is the number of pending nodes of groups stopped by a failed pre hook; they are never
// scheduled, so the plan completes without them.
func stoppedNodes(status *patchv1alpha1.PatchPlanStatus) int {
	n := 0
	for _, g := range status.Groups {
		if preHookFailed(status, g.Name) != nil {
			n += g.Pending
		}
	}
	return n
}

// gateOnPreHooks runs the plan's pre hooks and then those of group, and returns how long to wait, or
// zero once all have succeeded. A failure is left in status for the next reconcile to act on: a
// plan pre hook fails the plan, a group pre hook stops the group.
func (r *PatchPlanReconciler) gateOnPreHooks(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, group string) (time.Duration, error) {
	for _, scope := range []string{"", group} {
		hooks := hooksOf(&patchPlan.Spec, scope)
		if hooks == nil || len(hooks.Pre) == 0 {
			continue
		}
		running, err := r.hooks(patchPlan).run(ctx, scope, patchv1alpha1.HookPre, hooks.Pre)
		if err != nil {
			return 0, err
		}
		if running != "" {
			return requeueForHooks, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
				if scope == "" {
					s.Phase = patchv1alpha1.PatchPhasePreHooks
				}
				s.Message = "Running pre hook " + running
			})
		}
		if preHookFailed(&patchPlan.Status, scope) != nil {
			return requeueImmediate, nil
		}
	}
	return 0, nil
}

// gateOnPostHooks runs the post hooks of a group that has started (a pre hook ran or a node was
// scheduled) and returns how long to wait, or zero once all have finished.
func (r *PatchPlanReconciler) gateOnPostHooks(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, group *scheduling.Group, jobsByNode map[string]*patchv1alpha1.PatchJob) (time.Duration, error) {
	hooks := hooksOf(&patchPlan.Spec, group.Name)
	if hooks == nil || len(hooks.Post) == 0 || !groupStarted(patchPlan, group, jobsByNode) {
		return 0, nil
	}
	running, err := r.hooks(patchPlan).run(ctx, group.Name, patchv1alpha1.HookPost, hooks.Post)
	if err != nil || running == "" {
		return 0, err
	}
	return requeueForHooks, nil
}

func groupStarted(patchPlan *patchv1alpha1.PatchPlan, group *scheduling.Group, jobsByNode map[string]*patchv1alpha1.PatchJob) bool {
	for _, h := range patchPlan.Status.Hooks {
		if h.Group == group.Name && h.Stage == patchv1alpha1.HookPre {
			return true
		}
	}
	for i := range group.Nodes {
		if _, ok := jobsByNode[group.Nodes[i].Name]; ok {
			return true
		}
	}
	return false
}

// finishRollout runs the post hooks of a plan that reached a terminal phase: first those of every
// started group, then the plan's own, provided a plan pre hook ran or a node was scheduled. Pre hooks
// still running (the plan was cancelled meanwhile) and, when the plan has node hooks, running nodes
// are awaited first so cleanup never overlaps them.
func (r *PatchPlanReconciler) finishRollout(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout, jobsByNode map[string]*patchv1alpha1.PatchJob) (ctrl.Result, error) {
	for i := range patchPlan.Status.Hooks {
		h := patchPlan.Status.Hooks[i]
		if h.Stage != patchv1alpha1.HookPre || h.Phase != patchv1alpha1.HookRunning {
			continue
		}
		hooks := hooksOf(&patchPlan.Spec, h.Group).Stage(patchv1alpha1.HookPre)
		var spec *patchv1alpha1.Hook
		if j := slices.IndexFunc(hooks, func(x patchv1alpha1.Hook) bool { return x.Name == h.Name }); j >= 0 {
			spec = &hooks[j]
		}
		running, err := r.hooks(patchPlan).observe(ctx, h, spec)
		if err != nil || running {
			return ctrl.Result{RequeueAfter: requeueForHooks}, err
		}
	}
	// A running node may still reach its node hooks, which must not overlap the post hooks.
	if usesNodeHooks(&patchPlan.Spec) {
		for _, job := range jobsByNode {
			if !job.Status.Phase.IsTerminal() {
				return ctrl.Result{RequeueAfter: requeueForHooks}, nil
			}
		}
	}

	for i := range rollout.Groups {
		if wait, err := r.gateOnPostHooks(ctx, patchPlan, &rollout.Groups[i], jobsByNode); err != nil || wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, err
		}
	}

	hooks := patchPlan.Spec.Hooks
	if hooks != nil && len(hooks.Post) > 0 && (preHooksStarted(&patchPlan.Status, "") || len(jobsByNode) > 0) {
		running, err := r.hooks(patchPlan).run(ctx, "", patchv1alpha1.HookPost, hooks.Post)
		if err != nil || running != "" {
			return ctrl.Result{RequeueAfter: requeueForHooks}, err
		}
	}
	return terminalResult(patchPlan), nil
}

// hookRunner starts and observes the hook Jobs of one owner, a PatchPlan (pre and post hooks) or a
// PatchJob (preNode and postNode hooks), and records them in the owner's status.
type hookRunner struct {
	client     client.Client
	apiReader  client.Reader
	scheme     *runtime.Scheme
	recorder   events.EventRecorder
	namespaces []string

	plan *patchv1alpha1.PatchPlan
	// owner owns the hook Jobs and receives their Events.
	owner    client.Object
	statuses *[]patchv1alpha1.HookStatus
	save     func(ctx context.Context, mutate func(*[]patchv1alpha1.HookStatus)) error
	jobName  func(group string, stage patchv1alpha1.HookStage, name string) string

	// group and node are set for node hooks: the node's group, also for hooks declared on the plan.
	group string
	node  string
	// env is injected after the plan-wide variables.
	env []corev1.EnvVar
}

// hooks returns the runner of the plan's own and its groups' pre and post hooks.
func (r *PatchPlanReconciler) hooks(patchPlan *patchv1alpha1.PatchPlan) *hookRunner {
	return &hookRunner{
		client: r.Client, apiReader: r.APIReader, scheme: r.Scheme, recorder: r.Recorder, namespaces: r.HookNamespaces,
		plan: patchPlan, owner: patchPlan, statuses: &patchPlan.Status.Hooks,
		save: func(ctx context.Context, mutate func(*[]patchv1alpha1.HookStatus)) error {
			return r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) { mutate(&s.Hooks) })
		},
		jobName: func(group string, stage patchv1alpha1.HookStage, name string) string {
			return hookJobName(patchPlan.Name, group, string(stage), name)
		},
	}
}

// run advances the hooks of one scope and stage, one at a time in order, and returns the name of the
// hook still running, or "" once all have finished. Pre and preNode hooks stop at the first failure.
func (r *hookRunner) run(ctx context.Context, group string, stage patchv1alpha1.HookStage, hooks []patchv1alpha1.Hook) (string, error) {
	for i := range hooks {
		h := &hooks[i]
		st := findHookStatus(*r.statuses, group, stage, h.Name)
		if st == nil {
			if err := r.start(ctx, group, stage, h); err != nil {
				return hookLabel(group, stage, h.Name), err
			}
			// A rejected hook is recorded as Failed right away and handled like any failed hook below.
			if st = findHookStatus(*r.statuses, group, stage, h.Name); st.Phase == patchv1alpha1.HookRunning {
				return hookLabel(group, stage, h.Name), nil
			}
		}
		if st.Phase == patchv1alpha1.HookRunning {
			running, err := r.observe(ctx, *st, h)
			if err != nil || running {
				return hookLabel(group, stage, h.Name), err
			}
			st = findHookStatus(*r.statuses, group, stage, h.Name)
		}
		if st.Phase == patchv1alpha1.HookFailed && (stage == patchv1alpha1.HookPre || stage == patchv1alpha1.HookPreNode) {
			return "", nil
		}
	}
	return "", nil
}

func hookLabel(group string, stage patchv1alpha1.HookStage, name string) string {
	if group == "" {
		return fmt.Sprintf("%s (%s)", name, stage)
	}
	return fmt.Sprintf("%s (group %s, %s)", name, group, stage)
}

// hookNamespace returns the namespace h runs in. Hooks never run in a namespace the admin has not
// listed, not even the operator namespace. The namespace may only be omitted when exactly one is
// allowed; it is never picked by list order.
func hookNamespace(allowed []string, h *patchv1alpha1.Hook) (string, error) {
	switch {
	case len(allowed) == 0:
		return "", errors.New("no hook namespace is allowed; set hooks.namespaces (--hook-namespaces)")
	case h.Namespace == "" && len(allowed) == 1:
		return allowed[0], nil
	case h.Namespace == "":
		return "", fmt.Errorf("namespace is required, allowed: %s", strings.Join(allowed, ", "))
	case !slices.Contains(allowed, h.Namespace):
		return "", fmt.Errorf("namespace %q is not allowed, allowed: %s", h.Namespace, strings.Join(allowed, ", "))
	}
	return h.Namespace, nil
}

// checkHooks fails preflight for any hook, of the plan or a group, whose namespace is missing or not
// allowed, or that sets a reserved KANGAL_ variable, so the plan stops before a node is touched and
// no post hook is lost later.
func (r *PatchPlanReconciler) checkHooks(spec *patchv1alpha1.PatchPlanSpec, res *preflightResult) {
	checked, failed := 0, false
	for _, group := range append([]string{""}, slices.Sorted(maps.Keys(spec.Groups))...) {
		for _, stage := range []patchv1alpha1.HookStage{patchv1alpha1.HookPre, patchv1alpha1.HookPost, patchv1alpha1.HookPreNode, patchv1alpha1.HookPostNode} {
			hooks := hooksOf(spec, group).Stage(stage)
			for i := range hooks {
				checked++
				label := hookLabel(group, stage, hooks[i].Name)
				if _, err := hookNamespace(r.HookNamespaces, &hooks[i]); err != nil {
					res.fail(reasonInvalidHookNamespace, "hook %s: %v", label, err)
					failed = true
				}
				for _, e := range hooks[i].Env {
					if strings.HasPrefix(e.Name, "KANGAL_") {
						res.fail(reasonReservedHookEnv, "hook %s: env %s is reserved, names starting with KANGAL_ are set by the operator", label, e.Name)
						failed = true
					}
				}
			}
		}
	}
	if checked > 0 && !failed {
		res.pass("%d hook(s) use an allowed namespace and no reserved variable", checked)
	}
}

// failedPhase is how a failure of h is recorded: Ignored when its onFailure is Ignore. h is nil for
// a hook removed from the spec while it ran.
func failedPhase(h *patchv1alpha1.Hook) patchv1alpha1.HookPhase {
	if h != nil && h.OnFailure == patchv1alpha1.HookOnFailureIgnore {
		return patchv1alpha1.HookIgnored
	}
	return patchv1alpha1.HookFailed
}

// finished records the outcome of a hook with an Event and a log line.
func (r *hookRunner) finished(ctx context.Context, st patchv1alpha1.HookStatus, phase patchv1alpha1.HookPhase, message string) {
	label := hookLabel(st.Group, st.Stage, st.Name)
	switch phase {
	case patchv1alpha1.HookSucceeded:
		recordEvent(r.recorder, r.owner, corev1.EventTypeNormal, "HookSucceeded", "hook %s succeeded", label)
	case patchv1alpha1.HookIgnored:
		recordEvent(r.recorder, r.owner, corev1.EventTypeNormal, "HookFailureIgnored", "hook %s failed, ignored: %s", label, message)
	default:
		recordEvent(r.recorder, r.owner, corev1.EventTypeWarning, "HookFailed", "hook %s failed: %s", label, message)
	}
	log.FromContext(ctx).Info("hook finished", "hook", st.Name, "group", st.Group, "stage", st.Stage, "node", r.node, "phase", phase, "message", message)
}

// start creates the hook's Job and records it as Running. The Job name is derived from the hook,
// so a create repeated after a restart finds the existing Job. A hook whose namespace is not allowed
// is recorded as failed instead, without creating anything.
func (r *hookRunner) start(ctx context.Context, group string, stage patchv1alpha1.HookStage, h *patchv1alpha1.Hook) error {
	namespace, err := hookNamespace(r.namespaces, h)
	if err != nil {
		st := patchv1alpha1.HookStatus{Group: group, Stage: stage, Name: h.Name, Job: r.jobName(group, stage, h.Name), Phase: failedPhase(h), Message: err.Error()}
		r.finished(ctx, st, st.Phase, "rejected: "+err.Error())
		return r.save(ctx, func(s *[]patchv1alpha1.HookStatus) {
			now := metav1.Now()
			st.StartTime, st.CompletionTime = now, &now
			*s = append(*s, st)
		})
	}

	job := r.hookJob(group, stage, h, namespace)
	if err := ctrl.SetControllerReference(r.owner, job, r.scheme); err != nil {
		return err
	}
	if err := r.client.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create hook Job %s/%s: %w", namespace, job.Name, err)
	}

	recordEvent(r.recorder, r.owner, corev1.EventTypeNormal, "HookStarted", "hook %s started as Job %s/%s", hookLabel(group, stage, h.Name), job.Namespace, job.Name)
	log.FromContext(ctx).Info("started hook", "hook", h.Name, "group", group, "stage", stage, "node", r.node, "job", job.Name, "namespace", namespace)
	return r.save(ctx, func(s *[]patchv1alpha1.HookStatus) {
		*s = append(*s, patchv1alpha1.HookStatus{
			Group: group, Stage: stage, Name: h.Name, Job: job.Name, Namespace: namespace,
			Phase: patchv1alpha1.HookRunning, StartTime: metav1.Now(),
		})
	})
}

// observe records the outcome of a running hook's Job and reports whether it still runs. The Job
// enforces the timeout itself through activeDeadlineSeconds, so a timed out hook fails like any other.
func (r *hookRunner) observe(ctx context.Context, st patchv1alpha1.HookStatus, h *patchv1alpha1.Hook) (bool, error) {
	var job batchv1.Job
	key := types.NamespacedName{Namespace: st.Namespace, Name: st.Job}
	phase, message := patchv1alpha1.HookFailed, "Job "+st.Job+" was deleted"
	if !slices.Contains(r.namespaces, key.Namespace) {
		// The operator has no rights and no cache there, so the Job can never be observed.
		message = fmt.Sprintf("Job %s cannot be observed: namespace %q is no longer allowed for hooks", st.Job, key.Namespace)
	} else {
		err := r.client.Get(ctx, key, &job)
		if apierrors.IsNotFound(err) {
			// The Job cache can lag behind the owner's cache, so confirm the deletion against the API server.
			err = r.apiReader.Get(ctx, key, &job)
		}
		if err == nil {
			var finished bool
			if phase, message, finished = jobOutcome(&job); !finished {
				return true, nil
			}
		} else if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	if phase == patchv1alpha1.HookFailed {
		phase = failedPhase(h)
	}

	r.finished(ctx, st, phase, message)
	return false, r.save(ctx, func(s *[]patchv1alpha1.HookStatus) {
		cur := findHookStatus(*s, st.Group, st.Stage, st.Name)
		cur.Phase, cur.Message, cur.CompletionTime = phase, message, ptr.To(metav1.Now())
	})
}

// jobOutcome reports whether the Job has finished and how.
func jobOutcome(job *batchv1.Job) (patchv1alpha1.HookPhase, string, bool) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return patchv1alpha1.HookSucceeded, "", true
		case batchv1.JobFailed:
			return patchv1alpha1.HookFailed, fmt.Sprintf("%s: %s", c.Reason, c.Message), true
		}
	}
	return "", "", false
}

// hookEnv is the variables injected into every hook: the plan, the stage, the plan's targets and,
// for group and node hooks, the group.
func hookEnv(patchPlan *patchv1alpha1.PatchPlan, stage patchv1alpha1.HookStage, group string) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "KANGAL_PLAN", Value: patchPlan.Name},
		{Name: "KANGAL_STAGE", Value: string(stage)},
		{Name: "KANGAL_TARGET_TALOS_VERSION", Value: patchPlan.Spec.Target.TalosVersion},
		{Name: "KANGAL_TARGET_KUBERNETES_VERSION", Value: patchPlan.Spec.Target.KubernetesVersion},
	}
	if group != "" {
		env = append(env, corev1.EnvVar{Name: "KANGAL_GROUP", Value: group})
	}
	return env
}

// hookJob builds the Job of a hook in namespace: hardened, bounded by the hook timeout and removed
// together with the plan's other history after spec.retention.history.
func (r *hookRunner) hookJob(scope string, stage patchv1alpha1.HookStage, h *patchv1alpha1.Hook, namespace string) *batchv1.Job {
	timeout := patchv1alpha1.DefaultHookTimeout
	if h.Timeout != nil {
		timeout = h.Timeout.Duration
	}
	group := cmp.Or(r.group, scope)
	labels := map[string]string{patchv1alpha1.LabelPatchPlan: r.plan.Name, patchv1alpha1.LabelHookStage: string(stage)}
	if group != "" {
		labels[patchv1alpha1.LabelGroup] = group
	}
	if r.node != "" {
		labels[patchv1alpha1.LabelNode] = r.node
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: r.jobName(scope, stage, h.Name), Namespace: namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(ptr.Deref(h.BackoffLimit, 0)),
			ActiveDeadlineSeconds:   ptr.To(int64(timeout.Seconds())),
			TTLSecondsAfterFinished: ptr.To(int32(min(r.plan.HistoryRetention().Seconds(), math.MaxInt32))),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: h.ServiceAccountName,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						RunAsUser:      ptr.To(int64(hookUser)),
						RunAsGroup:     ptr.To(int64(hookUser)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:    "hook",
						Image:   h.Image,
						Command: h.Command,
						Args:    h.Args,
						// Injected last so they win over the hook's own variables.
						Env:     slices.Concat(h.Env, hookEnv(r.plan, stage, group), r.env),
						EnvFrom: h.EnvFrom,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							ReadOnlyRootFilesystem:   ptr.To(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}},
					}},
					Volumes: []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
				},
			},
		},
	}
}

var invalidNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// hookJobName is a readable, valid and unique Job name: the sanitized parts, cut to fit, plus a hash
// of the exact values.
func hookJobName(parts ...string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.Join(parts, "/")))
	base := invalidNameChars.ReplaceAllString(strings.ToLower(strings.Join(parts, "-")), "-")
	base = strings.Trim(strings.ReplaceAll(base, "--", "-"), "-")
	if len(base) > 54 {
		base = strings.TrimRight(base[:54], "-")
	}
	return fmt.Sprintf("%s-%08x", base, h.Sum32())
}
