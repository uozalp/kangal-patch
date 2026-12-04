package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
)

func volumeAttachment(name, node string) *storagev1.VolumeAttachment {
	return &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       storagev1.VolumeAttachmentSpec{NodeName: node, Attacher: "csi.example"},
	}
}

// drainedHarness walks a job with a volume on n1 (and one on another node) to just after the drain.
func drainedHarness(t *testing.T) *jobHarness {
	t.Helper()
	h := newJobHarness(t, "v1.10.0",
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}},
		volumeAttachment("pvc-db", "n1"), volumeAttachment("pvc-other", "n2"))
	h.step() // init
	h.step() // health gate
	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseDraining)
	return h
}

func TestPatchJobWaitsForVolumeDetach(t *testing.T) {
	h := drainedHarness(t)
	ctx := context.Background()

	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseWaitingForVolumes)
	if msg := h.job().Status.Message; !strings.Contains(msg, "1 volume attachment(s) to detach: pvc-db") {
		t.Fatalf("message = %q, want the attachment on n1 only", msg)
	}
	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseWaitingForVolumes)
	if !h.node().Spec.Unschedulable {
		t.Fatal("node uncordoned while waiting for volumes")
	}

	if err := h.r.Delete(ctx, volumeAttachment("pvc-db", "n1")); err != nil {
		t.Fatal(err)
	}
	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseUpgrading)
}

func TestPatchJobVolumeDetachTimeout(t *testing.T) {
	tests := []struct {
		name  string
		group *patchv1alpha1.VolumeDetachSpec
		want  patchv1alpha1.PatchJobPhase
	}{
		{"plan default Fail fails the job and releases the cordon", nil, patchv1alpha1.PatchJobPhaseFailed},
		{"group Continue overrides the plan", &patchv1alpha1.VolumeDetachSpec{OnTimeout: patchv1alpha1.VolumeDetachContinue}, patchv1alpha1.PatchJobPhaseUpgrading},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := drainedHarness(t)
			ctx := context.Background()

			var plan patchv1alpha1.PatchPlan
			if err := h.r.Get(ctx, types.NamespacedName{Name: "plan"}, &plan); err != nil {
				t.Fatal(err)
			}
			plan.Spec.VolumeDetach = &patchv1alpha1.VolumeDetachSpec{Timeout: &metav1.Duration{Duration: time.Minute}}
			plan.Spec.Groups = map[string]patchv1alpha1.GroupSpec{"db": {VolumeDetach: tt.group}}
			if err := h.r.Update(ctx, &plan); err != nil {
				t.Fatal(err)
			}
			j := h.job()
			j.Spec.Group = "db"
			if err := h.r.Update(ctx, j); err != nil {
				t.Fatal(err)
			}

			h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseWaitingForVolumes)
			j = h.job()
			j.Status.VolumeDetachStartTime = &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
			if err := h.r.Status().Update(ctx, j); err != nil {
				t.Fatal(err)
			}
			h.wantPhase(h.step(), tt.want)
			if tt.want == patchv1alpha1.PatchJobPhaseFailed && h.node().Spec.Unschedulable {
				t.Error("node left cordoned after a failure before the reboot")
			}
		})
	}
}

func TestPatchJobSkipsVolumeDetach(t *testing.T) {
	disabled := false
	tests := []struct {
		name   string
		extra  bool // a second node, so the cluster is not single-node
		detach *patchv1alpha1.VolumeDetachSpec
	}{
		{"single-node cluster", false, nil},
		{"disabled", true, &patchv1alpha1.VolumeDetachSpec{Enabled: &disabled}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extra := []client.Object{volumeAttachment("pvc-db", "n1")}
			if tt.extra {
				extra = append(extra, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}})
			}
			h := newJobHarness(t, "v1.10.0", extra...)
			ctx := context.Background()
			var plan patchv1alpha1.PatchPlan
			if err := h.r.Get(ctx, types.NamespacedName{Name: "plan"}, &plan); err != nil {
				t.Fatal(err)
			}
			plan.Spec.VolumeDetach = tt.detach
			if err := h.r.Update(ctx, &plan); err != nil {
				t.Fatal(err)
			}
			h.step()
			h.step()
			h.step()
			h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseUpgrading)
		})
	}
}

func TestPatchJobVolumeDetachContinueIfOrphaned(t *testing.T) {
	pvName := "pv-1"
	tests := []struct {
		name     string
		pv       bool // the PV exists and is bound to ns/claim
		daemonPd bool // a DaemonSet pod on the node mounts the claim
		want     patchv1alpha1.PatchJobPhase
	}{
		{"PV gone continues", false, false, patchv1alpha1.PatchJobPhaseUpgrading},
		{"claim unused by pods continues", true, false, patchv1alpha1.PatchJobPhaseUpgrading},
		{"claim mounted by a pod fails", true, true, patchv1alpha1.PatchJobPhaseFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			va := volumeAttachment("csi-1", "n1")
			va.Spec.Source.PersistentVolumeName = &pvName
			extra := []client.Object{&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}}, va}
			if tt.pv {
				extra = append(extra, &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: pvName},
					Spec: corev1.PersistentVolumeSpec{
						ClaimRef: &corev1.ObjectReference{Namespace: "ns", Name: "claim"},
					},
				})
			}
			if tt.daemonPd {
				extra = append(extra, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ds-x", Namespace: "ns",
						OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "ds", APIVersion: "apps/v1", UID: "u"}},
					},
					Spec: corev1.PodSpec{NodeName: "n1", Volumes: []corev1.Volume{{
						Name:         "data",
						VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "claim"}},
					}}},
				})
			}
			h := newJobHarness(t, "v1.10.0", extra...)
			ctx := context.Background()
			var plan patchv1alpha1.PatchPlan
			if err := h.r.Get(ctx, types.NamespacedName{Name: "plan"}, &plan); err != nil {
				t.Fatal(err)
			}
			plan.Spec.VolumeDetach = &patchv1alpha1.VolumeDetachSpec{
				Timeout:   &metav1.Duration{Duration: time.Minute},
				OnTimeout: patchv1alpha1.VolumeDetachContinueIfOrphaned,
			}
			if err := h.r.Update(ctx, &plan); err != nil {
				t.Fatal(err)
			}
			h.step() // init
			h.step() // health gate
			h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseDraining)
			h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseWaitingForVolumes)

			j := h.job()
			j.Status.VolumeDetachStartTime = &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
			if err := h.r.Status().Update(ctx, j); err != nil {
				t.Fatal(err)
			}
			h.wantPhase(h.step(), tt.want)
		})
	}
}
