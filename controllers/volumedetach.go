package controllers

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/nodeutil"
)

// +kubebuilder:rbac:groups=storage.k8s.io,resources=volumeattachments,verbs=get;list;watch

const maxVolumeNamesInMessage = 5

// waitForVolumeDetach holds a drained node until no VolumeAttachment points at it, so no volume is
// still attached when the node reboots, then moves the job to Upgrading. A node without attachments
// passes straight through. On timeout the job fails, or continues with a warning when
// volumeDetach.onTimeout is Continue.
func (r *PatchJobReconciler) waitForVolumeDetach(ctx context.Context, original, patchJob *patchv1alpha1.PatchJob) (ctrl.Result, error) {
	patchPlan, err := r.getPatchPlan(ctx, patchJob)
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to get PatchPlan", err)
	}
	enabled, timeout, onTimeout := patchPlan.VolumeDetachFor(patchJob.Spec.Group)

	attached, err := r.attachedVolumes(ctx, patchJob.Spec.NodeName, enabled)
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to list volume attachments", err)
	}

	message := "drain complete, ready to upgrade"
	if len(attached) > 0 {
		if patchJob.Status.VolumeDetachStartTime == nil {
			patchJob.Status.VolumeDetachStartTime = &metav1.Time{Time: time.Now()}
			recordEvent(r.Recorder, patchJob, corev1.EventTypeNormal, "VolumeDetachWaiting", "node %s: waiting for %d volume attachment(s) to detach", patchJob.Spec.NodeName, len(attached))
		}
		names := truncatedList(attached, maxVolumeNamesInMessage)
		waited := time.Since(patchJob.Status.VolumeDetachStartTime.Time)
		if waited <= timeout {
			patchJob.Status.Phase = patchv1alpha1.PatchJobPhaseWaitingForVolumes
			patchJob.Status.Message = fmt.Sprintf("waiting for %d volume attachment(s) to detach: %s", len(attached), names)
			if err := r.patchStatus(ctx, original, patchJob); err != nil {
				return ctrl.Result{}, err
			}
			log.FromContext(ctx).Info("waiting for volumes to detach", "node", patchJob.Spec.NodeName, "attachments", names)
			return ctrl.Result{RequeueAfter: min(requeueForDrainCheck, max(timeout-waited, requeueImmediate))}, nil
		}
		recordEvent(r.Recorder, patchJob, corev1.EventTypeWarning, "VolumeDetachTimeout", "node %s: %d volume attachment(s) still attached after %s (onTimeout %s): %s",
			patchJob.Spec.NodeName, len(attached), timeout, onTimeout, names)
		if onTimeout != patchv1alpha1.VolumeDetachContinue {
			return r.failJob(ctx, original, patchJob, "volume detach timed out",
				fmt.Errorf("%d volume attachment(s) still attached after %s: %s", len(attached), timeout, names))
		}
		message = fmt.Sprintf("volume detach timed out after %s, upgrading anyway with %d attachment(s): %s", timeout, len(attached), names)
	}

	patchJob.Status.Phase = patchv1alpha1.PatchJobPhaseUpgrading
	patchJob.Status.Message = message
	if err := r.patchStatus(ctx, original, patchJob); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueForUpgradeStart}, nil
}

// attachedVolumes returns the names of the VolumeAttachments on the node. It returns none when the
// wait is disabled or the cluster has a single node, where drained pods have nowhere to go.
func (r *PatchJobReconciler) attachedVolumes(ctx context.Context, nodeName string, enabled bool) ([]string, error) {
	if !enabled {
		return nil, nil
	}
	nodes, err := nodeutil.ListMatchingNodes(ctx, r.Client, nil)
	if err != nil {
		return nil, err
	}
	if len(nodes) <= 1 {
		return nil, nil
	}

	var list storagev1.VolumeAttachmentList
	if err := r.List(ctx, &list); err != nil {
		return nil, err
	}
	var names []string
	for i := range list.Items {
		if list.Items[i].Spec.NodeName == nodeName {
			names = append(names, list.Items[i].Name)
		}
	}
	return names, nil
}
