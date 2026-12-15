package controllers

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/nodeutil"
)

// nodeHookScopes are the scopes of the job's node hooks in the order they run before the node: the
// plan, then the node's group. After the node they run in reverse.
func nodeHookScopes(patchJob *patchv1alpha1.PatchJob) []string {
	if patchJob.Spec.Group == "" {
		return []string{""}
	}
	return []string{"", patchJob.Spec.Group}
}

func hasNodeHooks(patchPlan *patchv1alpha1.PatchPlan, patchJob *patchv1alpha1.PatchJob, stage patchv1alpha1.HookStage) bool {
	return slices.ContainsFunc(nodeHookScopes(patchJob), func(scope string) bool {
		return len(hooksOf(&patchPlan.Spec, scope).Stage(stage)) > 0
	})
}

// usesNodeHooks reports whether the plan or any of its groups declares preNode or postNode hooks.
func usesNodeHooks(spec *patchv1alpha1.PatchPlanSpec) bool {
	for _, group := range append([]string{""}, slices.Collect(maps.Keys(spec.Groups))...) {
		if hooks := hooksOf(spec, group); hooks != nil && len(hooks.PreNode)+len(hooks.PostNode) > 0 {
			return true
		}
	}
	return false
}

// enterNodeHooks records that the node reached its node hooks, after which its postNode hooks run
// however it ends, and moves it on to next, through PreNodeHooks when it has preNode hooks.
func enterNodeHooks(patchPlan *patchv1alpha1.PatchPlan, patchJob *patchv1alpha1.PatchJob, next patchv1alpha1.PatchJobPhase) {
	patchJob.Status.NodeHooksStartTime = &metav1.Time{Time: time.Now()}
	patchJob.Status.Phase = next
	if hasNodeHooks(patchPlan, patchJob, patchv1alpha1.HookPreNode) {
		patchJob.Status.Phase = patchv1alpha1.PatchJobPhasePreNodeHooks
	}
}

// nodeHookRunner returns the parent plan and the runner of the job's node hooks. Node hooks need no
// Talos client, so they also run when Talos is unreachable; a deleted Node leaves its variables empty.
func (r *PatchJobReconciler) nodeHookRunner(ctx context.Context, patchJob *patchv1alpha1.PatchJob) (*patchv1alpha1.PatchPlan, *hookRunner, error) {
	patchPlan, err := r.getPatchPlan(ctx, patchJob)
	if err != nil {
		return nil, nil, err
	}
	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: patchJob.Spec.NodeName}, &node); err != nil && !apierrors.IsNotFound(err) {
		return nil, nil, err
	}
	ip, _ := nodeutil.GetNodeInternalIP(&node) // empty without an InternalIP
	env := []corev1.EnvVar{
		{Name: "KANGAL_NODE_NAME", Value: patchJob.Spec.NodeName},
		{Name: "KANGAL_NODE_UID", Value: string(node.UID)},
		{Name: "KANGAL_NODE_IP", Value: ip},
		{Name: "KANGAL_PROVIDER_ID", Value: node.Spec.ProviderID},
		{Name: "KANGAL_NODE_TALOS_VERSION", Value: patchJob.Status.CurrentTalosVersion},
		{Name: "KANGAL_NODE_KUBERNETES_VERSION", Value: node.Status.NodeInfo.KubeletVersion},
	}
	if patchJob.Status.Phase == patchv1alpha1.PatchJobPhasePostNodeHooks {
		env = append(env, corev1.EnvVar{Name: "KANGAL_NODE_RESULT", Value: string(patchJob.Status.NodeResult)})
	}
	return patchPlan, &hookRunner{
		client: r.Client, apiReader: r.APIReader, scheme: r.Scheme, recorder: r.Recorder, namespaces: r.HookNamespaces,
		plan: patchPlan, owner: patchJob, statuses: &patchJob.Status.Hooks,
		save: func(ctx context.Context, mutate func(*[]patchv1alpha1.HookStatus)) error {
			original := patchJob.DeepCopy()
			mutate(&patchJob.Status.Hooks)
			return r.patchStatus(ctx, original, patchJob)
		},
		// The UID gives a retried node (its failed PatchJob deleted) fresh Jobs.
		jobName: func(group string, stage patchv1alpha1.HookStage, name string) string {
			return hookJobName(patchPlan.Name, patchJob.Spec.NodeName, group, string(stage), name, string(patchJob.UID))
		},
		group: patchJob.Spec.Group, node: patchJob.Spec.NodeName, env: env,
	}, nil
}

// runPreNodeHooks runs the plan's and then the group's preNode hooks. A failure fails the node
// before it is cordoned.
func (r *PatchJobReconciler) runPreNodeHooks(ctx context.Context, patchJob *patchv1alpha1.PatchJob) (ctrl.Result, error) {
	original := patchJob.DeepCopy()
	patchPlan, hooks, err := r.nodeHookRunner(ctx, patchJob)
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to run preNode hooks", err)
	}
	for _, scope := range nodeHookScopes(patchJob) {
		running, err := hooks.run(ctx, scope, patchv1alpha1.HookPreNode, hooksOf(&patchPlan.Spec, scope).Stage(patchv1alpha1.HookPreNode))
		if err != nil {
			return r.retryOrFail(ctx, original, patchJob, "failed to run preNode hooks", err)
		}
		if running != "" {
			return ctrl.Result{RequeueAfter: requeueForHooks}, nil
		}
		if st := failedHook(patchJob.Status.Hooks, scope, patchv1alpha1.HookPreNode); st != nil {
			return r.failJob(ctx, original, patchJob, "preNode hook "+st.Name+" failed", errors.New(st.Message))
		}
	}

	original = patchJob.DeepCopy()
	// Only the Talos path comes through the health gate, whose start time is kept until here to tell.
	patchJob.Status.Phase = patchv1alpha1.PatchJobPhaseUpgradingKubernetes
	if patchJob.Status.HealthGateStartTime != nil {
		patchJob.Status.Phase = nextAfterHealthGate(patchPlan, patchJob)
		patchJob.Status.HealthGateStartTime = nil
	}
	return ctrl.Result{RequeueAfter: requeueImmediate}, r.patchStatus(ctx, original, patchJob)
}

// runPostNodeHooks runs the group's and then the plan's postNode hooks, all of them even after a
// failure, and then ends the node with the result recorded before. A failed postNode hook never
// changes that result.
func (r *PatchJobReconciler) runPostNodeHooks(ctx context.Context, patchJob *patchv1alpha1.PatchJob) (ctrl.Result, error) {
	original := patchJob.DeepCopy()
	patchPlan, hooks, err := r.nodeHookRunner(ctx, patchJob)
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to run postNode hooks", err)
	}
	scopes := nodeHookScopes(patchJob)
	slices.Reverse(scopes)
	for _, scope := range scopes {
		running, err := hooks.run(ctx, scope, patchv1alpha1.HookPostNode, hooksOf(&patchPlan.Spec, scope).Stage(patchv1alpha1.HookPostNode))
		if err != nil {
			return r.retryOrFail(ctx, original, patchJob, "failed to run postNode hooks", err)
		}
		if running != "" {
			return ctrl.Result{RequeueAfter: requeueForHooks}, nil
		}
	}

	original = patchJob.DeepCopy()
	patchJob.Status.Phase = patchJob.Status.NodeResult
	for _, h := range patchJob.Status.Hooks {
		if h.Stage == patchv1alpha1.HookPostNode && h.Phase == patchv1alpha1.HookFailed {
			patchJob.Status.Message += "; postNode hook " + h.Name + " failed"
		}
	}
	return ctrl.Result{}, r.patchStatus(ctx, original, patchJob)
}

// finishNode ends the node with result (Completed or Failed). A node that reached its node hooks
// runs its postNode hooks first; a failure while they run ends it with the result recorded before.
func (r *PatchJobReconciler) finishNode(ctx context.Context, original, patchJob *patchv1alpha1.PatchJob, result patchv1alpha1.PatchJobPhase, message string) (ctrl.Result, error) {
	switch {
	case original.Status.Phase == patchv1alpha1.PatchJobPhasePostNodeHooks:
		patchJob.Status.Phase = patchJob.Status.NodeResult
		patchJob.Status.Message = original.Status.Message + "; " + message
	case patchJob.Status.NodeHooksStartTime != nil && r.hasPostNodeHooks(ctx, patchJob):
		patchJob.Status.Phase = patchv1alpha1.PatchJobPhasePostNodeHooks
		patchJob.Status.NodeResult = result
		patchJob.Status.Message = message
	default:
		patchJob.Status.Phase = result
		patchJob.Status.Message = message
	}
	if err := r.patchStatus(ctx, original, patchJob); err != nil {
		log.FromContext(ctx).Error(err, "failed to update status")
		return ctrl.Result{}, err // retry so the outcome is recorded
	}
	if patchJob.Status.Phase.IsTerminal() {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: requeueImmediate}, nil
}

// hasPostNodeHooks reports whether the node has postNode hooks. When the plan cannot be read it
// assumes so: PostNodeHooks reads it again with retries, so a mute set by a preNode hook is not left.
func (r *PatchJobReconciler) hasPostNodeHooks(ctx context.Context, patchJob *patchv1alpha1.PatchJob) bool {
	patchPlan, err := r.getPatchPlan(ctx, patchJob)
	return err != nil || hasNodeHooks(patchPlan, patchJob, patchv1alpha1.HookPostNode)
}
