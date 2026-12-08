package controllers

import (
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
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
	for i, h := range status.Hooks {
		if h.Stage == patchv1alpha1.HookPre && h.Group == group && h.Phase == patchv1alpha1.HookFailed {
			return &status.Hooks[i]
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
		running, err := r.runHooks(ctx, patchPlan, scope, patchv1alpha1.HookPre, hooks.Pre)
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
	running, err := r.runHooks(ctx, patchPlan, group.Name, patchv1alpha1.HookPost, hooks.Post)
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
// still running (the plan was cancelled meanwhile) are awaited first so cleanup never overlaps them.
func (r *PatchPlanReconciler) finishRollout(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout, jobsByNode map[string]*patchv1alpha1.PatchJob) (ctrl.Result, error) {
	for i := range patchPlan.Status.Hooks {
		h := patchPlan.Status.Hooks[i]
		if h.Stage != patchv1alpha1.HookPre || h.Phase != patchv1alpha1.HookRunning {
			continue
		}
		running, err := r.observeHook(ctx, patchPlan, h)
		if err != nil || running {
			return ctrl.Result{RequeueAfter: requeueForHooks}, err
		}
	}

	for i := range rollout.Groups {
		if wait, err := r.gateOnPostHooks(ctx, patchPlan, &rollout.Groups[i], jobsByNode); err != nil || wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, err
		}
	}

	hooks := patchPlan.Spec.Hooks
	if hooks != nil && len(hooks.Post) > 0 && (preHooksStarted(&patchPlan.Status, "") || len(jobsByNode) > 0) {
		running, err := r.runHooks(ctx, patchPlan, "", patchv1alpha1.HookPost, hooks.Post)
		if err != nil || running != "" {
			return ctrl.Result{RequeueAfter: requeueForHooks}, err
		}
	}
	return terminalResult(patchPlan), nil
}

// runHooks advances the hooks of one scope and stage, one at a time in order, and returns the name of
// the hook still running, or "" once all have finished. Pre hooks stop at the first failure.
func (r *PatchPlanReconciler) runHooks(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, group string, stage patchv1alpha1.HookStage, hooks []patchv1alpha1.Hook) (string, error) {
	for i := range hooks {
		h := &hooks[i]
		st := findHookStatus(patchPlan.Status.Hooks, group, stage, h.Name)
		if st == nil {
			if err := r.startHook(ctx, patchPlan, group, stage, h); err != nil {
				return hookLabel(group, stage, h.Name), err
			}
			// A rejected hook is recorded as Failed right away and handled like any failed hook below.
			if st = findHookStatus(patchPlan.Status.Hooks, group, stage, h.Name); st.Phase == patchv1alpha1.HookRunning {
				return hookLabel(group, stage, h.Name), nil
			}
		}
		if st.Phase == patchv1alpha1.HookRunning {
			running, err := r.observeHook(ctx, patchPlan, *st)
			if err != nil || running {
				return hookLabel(group, stage, h.Name), err
			}
			st = findHookStatus(patchPlan.Status.Hooks, group, stage, h.Name)
		}
		if st.Phase == patchv1alpha1.HookFailed && stage == patchv1alpha1.HookPre {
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
func (r *PatchPlanReconciler) hookNamespace(h *patchv1alpha1.Hook) (string, error) {
	allowed := r.HookNamespaces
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

// checkHookNamespaces fails preflight for any hook, of the plan or a group, whose namespace is
// missing or not allowed, so the plan stops before a node is touched and no post hook is lost later.
func (r *PatchPlanReconciler) checkHookNamespaces(spec *patchv1alpha1.PatchPlanSpec, res *preflightResult) {
	checked, failed := 0, false
	check := func(group string, stage patchv1alpha1.HookStage, hooks []patchv1alpha1.Hook) {
		for i := range hooks {
			checked++
			if _, err := r.hookNamespace(&hooks[i]); err != nil {
				res.fail(reasonInvalidHookNamespace, "hook %s: %v", hookLabel(group, stage, hooks[i].Name), err)
				failed = true
			}
		}
	}
	for _, group := range append([]string{""}, slices.Sorted(maps.Keys(spec.Groups))...) {
		if hooks := hooksOf(spec, group); hooks != nil {
			check(group, patchv1alpha1.HookPre, hooks.Pre)
			check(group, patchv1alpha1.HookPost, hooks.Post)
		}
	}
	if checked > 0 && !failed {
		res.pass("%d hook(s) use an allowed namespace", checked)
	}
}

// startHook creates the hook's Job and records it as Running. The Job name is derived from the hook,
// so a create repeated after a restart finds the existing Job. A hook whose namespace is not allowed
// is recorded as Failed instead, without creating anything.
func (r *PatchPlanReconciler) startHook(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, group string, stage patchv1alpha1.HookStage, h *patchv1alpha1.Hook) error {
	namespace, err := r.hookNamespace(h)
	if err != nil {
		label := hookLabel(group, stage, h.Name)
		r.event(patchPlan, corev1.EventTypeWarning, "HookFailed", "hook %s rejected: %v", label, err)
		log.FromContext(ctx).Info("hook rejected", "hook", h.Name, "group", group, "stage", stage, "reason", err.Error())
		return r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
			now := metav1.Now()
			s.Hooks = append(s.Hooks, patchv1alpha1.HookStatus{
				Group: group, Stage: stage, Name: h.Name, Job: hookJobName(patchPlan.Name, group, stage, h.Name),
				Phase: patchv1alpha1.HookFailed, Message: err.Error(), StartTime: now, CompletionTime: &now,
			})
		})
	}

	job := r.hookJob(patchPlan, group, stage, h, namespace)
	if err := ctrl.SetControllerReference(patchPlan, job, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create hook Job %s/%s: %w", namespace, job.Name, err)
	}

	r.event(patchPlan, corev1.EventTypeNormal, "HookStarted", "hook %s started as Job %s/%s", hookLabel(group, stage, h.Name), job.Namespace, job.Name)
	log.FromContext(ctx).Info("started hook", "hook", h.Name, "group", group, "stage", stage, "job", job.Name, "namespace", namespace)
	return r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		s.Hooks = append(s.Hooks, patchv1alpha1.HookStatus{
			Group: group, Stage: stage, Name: h.Name, Job: job.Name, Namespace: namespace,
			Phase: patchv1alpha1.HookRunning, StartTime: metav1.Now(),
		})
	})
}

// observeHook records the outcome of a running hook's Job and reports whether it still runs. The Job
// enforces the timeout itself through activeDeadlineSeconds, so a timed out hook fails like any other.
func (r *PatchPlanReconciler) observeHook(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, st patchv1alpha1.HookStatus) (bool, error) {
	var job batchv1.Job
	key := types.NamespacedName{Namespace: st.Namespace, Name: st.Job}
	phase, message := patchv1alpha1.HookFailed, "Job "+st.Job+" was deleted"
	if !slices.Contains(r.HookNamespaces, key.Namespace) {
		// The operator has no rights and no cache there, so the Job can never be observed.
		message = fmt.Sprintf("Job %s cannot be observed: namespace %q is no longer allowed for hooks", st.Job, key.Namespace)
	} else {
		err := r.Get(ctx, key, &job)
		if apierrors.IsNotFound(err) {
			// The Job cache can lag behind the plan cache, so confirm the deletion against the API server.
			err = r.APIReader.Get(ctx, key, &job)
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

	label := hookLabel(st.Group, st.Stage, st.Name)
	if phase == patchv1alpha1.HookSucceeded {
		r.event(patchPlan, corev1.EventTypeNormal, "HookSucceeded", "hook %s succeeded", label)
	} else {
		r.event(patchPlan, corev1.EventTypeWarning, "HookFailed", "hook %s failed: %s", label, message)
	}
	log.FromContext(ctx).Info("hook finished", "hook", st.Name, "group", st.Group, "stage", st.Stage, "phase", phase, "message", message)
	return false, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		cur := findHookStatus(s.Hooks, st.Group, st.Stage, st.Name)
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

// hookJob builds the Job of a hook in namespace: hardened, bounded by the hook timeout and removed
// together with the plan's other history after spec.retention.history.
func (r *PatchPlanReconciler) hookJob(patchPlan *patchv1alpha1.PatchPlan, group string, stage patchv1alpha1.HookStage, h *patchv1alpha1.Hook, namespace string) *batchv1.Job {
	timeout := patchv1alpha1.DefaultHookTimeout
	if h.Timeout != nil {
		timeout = h.Timeout.Duration
	}
	labels := map[string]string{patchv1alpha1.LabelPatchPlan: patchPlan.Name}
	if group != "" {
		labels[patchv1alpha1.LabelGroup] = group
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: hookJobName(patchPlan.Name, group, stage, h.Name), Namespace: namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(ptr.Deref(h.BackoffLimit, 0)),
			ActiveDeadlineSeconds:   ptr.To(int64(timeout.Seconds())),
			TTLSecondsAfterFinished: ptr.To(int32(min(patchPlan.HistoryRetention().Seconds(), math.MaxInt32))),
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
						Env:     h.Env,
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

// hookJobName is a readable, valid and unique Job name: the sanitized plan, group, stage and hook
// names, cut to fit, plus a hash of the exact values.
func hookJobName(plan, group string, stage patchv1alpha1.HookStage, name string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(plan + "/" + group + "/" + string(stage) + "/" + name))
	base := invalidNameChars.ReplaceAllString(strings.ToLower(strings.Join([]string{plan, group, string(stage), name}, "-")), "-")
	base = strings.Trim(strings.ReplaceAll(base, "--", "-"), "-")
	if len(base) > 54 {
		base = strings.TrimRight(base[:54], "-")
	}
	return fmt.Sprintf("%s-%08x", base, h.Sum32())
}
