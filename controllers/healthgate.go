package controllers

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/nodeutil"
)

const (
	healthGateMinInterval = 30 * time.Second
	healthGateMaxInterval = 5 * time.Minute
	healthGateMessage     = "waiting for health gate: "
)

// waitForHealthGate holds a PatchJob in HealthGate (before drain) or PostRebootHealth (after reboot)
// until the cluster is healthy, and fails it once healthGate.timeout has passed. After a reboot the
// plan's and the group's healthChecks must pass as well.
func (r *PatchJobReconciler) waitForHealthGate(ctx context.Context, patchJob *patchv1alpha1.PatchJob) (ctrl.Result, error) {
	original := patchJob.DeepCopy()
	postReboot := patchJob.Status.Phase == patchv1alpha1.PatchJobPhasePostRebootHealth

	return r.withTalos(ctx, original, patchJob, func(talosClient talosAPI, node *corev1.Node, nodeAddr string, patchPlan *patchv1alpha1.PatchPlan) (ctrl.Result, error) {
		etcd, timeout := patchPlan.HealthGateFor(patchJob.Spec.Group)

		if patchJob.Status.HealthGateStartTime == nil {
			patchJob.Status.HealthGateStartTime = &metav1.Time{Time: time.Now()}
		}

		reason, err := r.healthGateReason(ctx, talosClient, node, nodeAddr, etcd)
		if err != nil {
			return r.retryOrFail(ctx, original, patchJob, "failed to check cluster health", err)
		}
		if reason == "" && postReboot {
			reason = failingHealthCheck(ctx, r.Client, patchPlan, patchJob.Spec.Group, patchJob.Status.Hooks)
		}

		if reason != "" {
			waited := time.Since(patchJob.Status.HealthGateStartTime.Time)
			if waited > timeout {
				return r.failJob(ctx, original, patchJob, "health gate timed out", fmt.Errorf("%s after %s", reason, timeout))
			}
			if !strings.HasPrefix(patchJob.Status.Message, healthGateMessage) {
				recordEvent(r.Recorder, patchJob, corev1.EventTypeWarning, "HealthGateFailing", "node %s: %s", patchJob.Spec.NodeName, reason)
			}
			patchJob.Status.Message = healthGateMessage + reason
			if err := r.patchStatus(ctx, original, patchJob); err != nil {
				return ctrl.Result{}, err
			}
			log.FromContext(ctx).Info("waiting for health gate", "node", patchJob.Spec.NodeName, "reason", reason)
			// Backs off by doubling the interval as the wait ages, never past the timeout.
			return ctrl.Result{RequeueAfter: min(max(waited, healthGateMinInterval), healthGateMaxInterval, max(timeout-waited, requeueImmediate))}, nil
		}

		recordEvent(r.Recorder, patchJob, corev1.EventTypeNormal, "HealthGatePassed", "node %s: cluster healthy", patchJob.Spec.NodeName)
		switch {
		case !postReboot:
			enterNodeHooks(patchPlan, patchJob, patchv1alpha1.PatchJobPhasePending)
			patchJob.Status.Message = "health gate passed, ready to drain"
			// PreNodeHooks keeps the start time to know it continues on the Talos path.
			if patchJob.Status.Phase != patchv1alpha1.PatchJobPhasePreNodeHooks {
				patchJob.Status.HealthGateStartTime = nil
			}
		case patchJob.Spec.Target.KubernetesVersion != "" && patchJob.Status.CurrentKubernetesVersion != patchJob.Spec.Target.KubernetesVersion:
			patchJob.Status.HealthGateStartTime = nil
			patchJob.Status.Phase = patchv1alpha1.PatchJobPhaseUpgradingKubernetes
			patchJob.Status.Message = "talos upgrade completed, ready to upgrade kubernetes"
		default:
			patchJob.Status.HealthGateStartTime = nil
			return r.finishNode(ctx, original, patchJob, patchv1alpha1.PatchJobPhaseCompleted, "upgrade completed successfully")
		}
		if err := r.patchStatus(ctx, original, patchJob); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueImmediate}, nil
	})
}

// healthGateReason returns why the cluster is not healthy enough to take down or release node, or
// "" when it is: the node and every control plane node are Ready, Talos reports the node running
// and ready and, for a control plane node with etcd enabled, etcd membership is complete.
// Unanswered Talos calls are reasons to wait, not errors.
func (r *PatchJobReconciler) healthGateReason(ctx context.Context, talosClient talosAPI, node *corev1.Node, nodeAddr string, etcd bool) (string, error) {
	if !nodeutil.IsReady(node) {
		return "node is not Ready", nil
	}

	controlPlane, err := nodeutil.ListControlPlaneNodes(ctx, r.Client)
	if err != nil {
		return "", err
	}
	var controlPlaneAddrs []string
	for i := range controlPlane {
		if !nodeutil.IsReady(&controlPlane[i]) {
			return fmt.Sprintf("control plane node %s is not Ready", controlPlane[i].Name), nil
		}
		addr, err := nodeutil.GetNodeInternalIP(&controlPlane[i])
		if err != nil {
			return "", err
		}
		controlPlaneAddrs = append(controlPlaneAddrs, addr)
	}

	reason, err := talosClient.MachineUnready(ctx, nodeAddr)
	if err != nil {
		return err.Error(), nil
	}
	if reason != "" {
		return reason, nil
	}

	if !etcd || !nodeutil.IsControlPlane(node) {
		return "", nil
	}
	return talosClient.EtcdUnhealthy(ctx, controlPlaneAddrs)
}

// controlPlaneBusy returns the control plane node another unfinished PatchJob, of any plan, is
// patching, or "" when none is. Control plane nodes are patched one at a time cluster-wide.
func (r *PatchPlanReconciler) controlPlaneBusy(ctx context.Context, node *corev1.Node) (string, error) {
	if !nodeutil.IsControlPlane(node) {
		return "", nil
	}
	controlPlaneNodes, err := nodeutil.ListControlPlaneNodes(ctx, r.Client)
	if err != nil {
		return "", err
	}
	controlPlane := map[string]bool{}
	for i := range controlPlaneNodes {
		controlPlane[controlPlaneNodes[i].Name] = true
	}

	var jobs patchv1alpha1.PatchJobList
	// Uncached: a job another plan created a moment ago must be visible.
	if err := r.APIReader.List(ctx, &jobs); err != nil {
		return "", err
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if j.Spec.NodeName != node.Name && controlPlane[j.Spec.NodeName] && !j.Status.Phase.IsTerminal() {
			return j.Spec.NodeName, nil
		}
	}
	return "", nil
}
