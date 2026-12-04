package controllers

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/nodeutil"
)

// +kubebuilder:rbac:groups=storage.k8s.io,resources=volumeattachments,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get

const maxVolumeNamesInMessage = 5

// waitForVolumeDetach holds a drained node until no VolumeAttachment points at it, so no volume is
// still attached when the node reboots, then moves the job to Upgrading. A node without attachments
// passes straight through. On timeout the job fails, or continues with a warning when
// volumeDetach.onTimeout is Continue, or ContinueIfOrphaned and no pod on the node uses the volumes.
func (r *PatchJobReconciler) waitForVolumeDetach(ctx context.Context, original, patchJob *patchv1alpha1.PatchJob) (ctrl.Result, error) {
	patchPlan, err := r.getPatchPlan(ctx, patchJob)
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to get PatchPlan", err)
	}
	enabled, timeout, onTimeout := patchPlan.VolumeDetachFor(patchJob.Spec.Group)

	attachments, err := r.attachedVolumes(ctx, patchJob.Spec.NodeName, enabled)
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to list volume attachments", err)
	}
	attached := make([]string, len(attachments))
	for i := range attachments {
		attached[i] = attachments[i].Name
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
		switch onTimeout {
		case patchv1alpha1.VolumeDetachContinue:
			message = fmt.Sprintf("volume detach timed out after %s, upgrading anyway with %d attachment(s): %s", timeout, len(attached), names)
		case patchv1alpha1.VolumeDetachContinueIfOrphaned:
			inUse, err := r.attachmentsInUse(ctx, patchJob.Spec.NodeName, attachments)
			if err != nil {
				return r.retryOrFail(ctx, original, patchJob, "failed to check volume usage", err)
			}
			if len(inUse) > 0 {
				return r.failJob(ctx, original, patchJob, "volume detach timed out",
					fmt.Errorf("%d volume attachment(s) still attached after %s and used by pods on the node: %s", len(inUse), timeout, truncatedList(inUse, maxVolumeNamesInMessage)))
			}
			message = fmt.Sprintf("volume detach timed out after %s, upgrading anyway: no pod on the node uses the %d attachment(s): %s", timeout, len(attached), names)
		default:
			return r.failJob(ctx, original, patchJob, "volume detach timed out",
				fmt.Errorf("%d volume attachment(s) still attached after %s: %s", len(attached), timeout, names))
		}
	}

	patchJob.Status.Phase = patchv1alpha1.PatchJobPhaseUpgrading
	patchJob.Status.Message = message
	if err := r.patchStatus(ctx, original, patchJob); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueForUpgradeStart}, nil
}

// attachedVolumes returns the VolumeAttachments on the node. It returns none when the
// wait is disabled or the cluster has a single node, where drained pods have nowhere to go.
func (r *PatchJobReconciler) attachedVolumes(ctx context.Context, nodeName string, enabled bool) ([]storagev1.VolumeAttachment, error) {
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
	var onNode []storagev1.VolumeAttachment
	for i := range list.Items {
		if list.Items[i].Spec.NodeName == nodeName {
			onNode = append(onNode, list.Items[i])
		}
	}
	return onNode, nil
}

// attachmentsInUse returns the attachments whose volume a pod still on the node mounts, described as
// "attachment (PVC namespace/name)". An attachment whose PV is gone or unbound is orphaned and left out.
// An attachment without a PV name (an inline volume) is treated as in use.
func (r *PatchJobReconciler) attachmentsInUse(ctx context.Context, nodeName string, attachments []storagev1.VolumeAttachment) ([]string, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.MatchingFields{"spec.nodeName": nodeName}); err != nil {
		return nil, fmt.Errorf("failed to list pods on node %s: %w", nodeName, err)
	}
	claims := map[types.NamespacedName]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, v := range pod.Spec.Volumes {
			switch {
			case v.PersistentVolumeClaim != nil:
				claims[types.NamespacedName{Namespace: pod.Namespace, Name: v.PersistentVolumeClaim.ClaimName}] = true
			case v.Ephemeral != nil:
				claims[types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name + "-" + v.Name}] = true
			}
		}
	}

	var inUse []string
	for i := range attachments {
		va := &attachments[i]
		pvName := va.Spec.Source.PersistentVolumeName
		if pvName == nil {
			inUse = append(inUse, va.Name)
			continue
		}
		var pv corev1.PersistentVolume
		if err := r.Get(ctx, types.NamespacedName{Name: *pvName}, &pv); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("failed to get PV %s: %w", *pvName, err)
		}
		ref := pv.Spec.ClaimRef
		if ref == nil {
			continue
		}
		if claim := (types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}); claims[claim] {
			inUse = append(inUse, fmt.Sprintf("%s (PVC %s)", va.Name, claim))
		}
	}
	return inUse, nil
}
