package controllers

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/provisioner"
	"github.com/uozalp/kangal-patch/internal/scheduling"
)

type fakeProvisioner struct {
	held     map[string]bool
	unheld   []string
	visible  bool
	state    provisioner.State
	stateErr error
}

func (f *fakeProvisioner) Preflight(context.Context, string, []corev1.Node, []corev1.Node) error {
	return nil
}

func (f *fakeProvisioner) Hold(_ context.Context, _ string, nodes []corev1.Node) (bool, error) {
	changed := false
	for _, n := range nodes {
		if !f.held[n.Name] {
			f.held[n.Name], changed = true, true
		}
	}
	return changed, nil
}

func (f *fakeProvisioner) Unhold(_ context.Context, _ string, nodes []corev1.Node) error {
	for _, n := range nodes {
		delete(f.held, n.Name)
		f.unheld = append(f.unheld, n.Name)
	}
	return nil
}

func (f *fakeProvisioner) ImageVisible(context.Context, []corev1.Node, []string) (bool, error) {
	return f.visible, nil
}

func (f *fakeProvisioner) State(context.Context, string, types.UID) (provisioner.State, error) {
	return f.state, f.stateErr
}

var karpenterGroup = patchv1alpha1.GroupSpec{
	Selector:    &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "k"}},
	Concurrency: 2,
	Provisioner: &patchv1alpha1.ProvisionerSpec{Karpenter: &patchv1alpha1.KarpenterSpec{ReplaceTimeout: &metav1.Duration{Duration: time.Minute}}},
}

func TestKarpenterGroupIsHeldThenPublishedThenActivatedAfterControlPlane(t *testing.T) {
	ctx := context.Background()
	spec := patchv1alpha1.PatchPlanSpec{
		Target:   patchv1alpha1.TargetSpec{TalosVersion: "v1.12.3", Source: "factory", Installer: "aws"},
		Groups:   map[string]patchv1alpha1.GroupSpec{"k": karpenterGroup},
		Strategy: patchv1alpha1.StrategySpec{Order: []string{patchv1alpha1.GroupControlPlane, "k"}},
	}
	plan := testPlan(spec)
	plan.Status.Image = &patchv1alpha1.ImageStatus{SchematicID: "abc"}
	rollout, err := scheduling.Resolve([]corev1.Node{
		testNode("cp-1", cpLabel, ""),
		testNode("k-1", "pool", "k", corev1.LabelArchStable, "amd64"),
		testNode("k-2", "pool", "k", corev1.LabelArchStable, "amd64"),
	}, spec)
	if err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvisioner{held: map[string]bool{}}
	r := testReconciler(t, plan)
	r.Provisioners = map[string]provisioner.Provisioner{patchv1alpha1.ProvisionerKarpenter: fp}
	r.ImagePublisher = &ImagePublisher{Image: "operator:dev", ClusterName: "prod", Timeout: time.Hour, CredentialsSecret: "aws"}
	activate := func(jobs map[string]*patchv1alpha1.PatchJob) time.Duration {
		t.Helper()
		wait, err := r.activateImage(ctx, plan, rollout, jobs)
		if err != nil {
			t.Fatal(err)
		}
		return wait
	}

	if wait := activate(jobsByNode(jobFor("cp-1", "controlPlane", patchv1alpha1.PatchJobPhaseRebooting))); wait != 0 || len(fp.held) != 0 {
		t.Fatalf("wait=%s held=%v, want nothing before the control plane finished", wait, fp.held)
	}

	done := jobsByNode(jobFor("cp-1", "controlPlane", patchv1alpha1.PatchJobPhaseCompleted))
	if wait := activate(done); wait == 0 || !fp.held["k-1"] || !fp.held["k-2"] {
		t.Fatalf("wait=%s held=%v, want every karpenter node held first", wait, fp.held)
	}
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs); err != nil || len(jobs.Items) != 0 {
		t.Fatalf("jobs=%d err=%v, want no publish Job in the round that held nodes", len(jobs.Items), err)
	}

	if wait := activate(done); wait == 0 {
		t.Fatal("want a wait while the publish Job runs")
	}
	name := hookJobName("plan", "image", "amd64")
	var job batchv1.Job
	if err := r.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: name}, &job); err != nil {
		t.Fatal(err)
	}
	env := job.Spec.Template.Spec.Containers[0].Env
	if !slices.Contains(env, corev1.EnvVar{Name: "SCHEMATIC_ID", Value: "abc"}) {
		t.Fatalf("env = %v, want the detected schematic", env)
	}
	if i := slices.IndexFunc(env, func(e corev1.EnvVar) bool { return e.Name == "AWS_SECRET_ACCESS_KEY" }); i < 0 ||
		env[i].ValueFrom.SecretKeyRef.Name != "aws" || env[i].ValueFrom.SecretKeyRef.Key != "secret_key" {
		t.Fatalf("env = %v, want AWS credentials from the Secret", env)
	}

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := r.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-x", Namespace: testNamespace, Labels: map[string]string{batchv1.JobNameLabel: name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Message: `{"imageID":"ami-1"}`},
		}}}},
	}
	status := pod.Status
	if err := r.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = status
	if err := r.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if wait := activate(done); wait == 0 || !strings.Contains(plan.Status.Message, "ami-1") || plan.Status.Image.Images[0].ImageID != "ami-1" {
		t.Fatalf("wait=%s status=%+v message=%q, want the image recorded and visibility awaited", wait, plan.Status.Image, plan.Status.Message)
	}

	fp.visible = true
	if wait := activate(done); wait != 0 || plan.Status.Image.ActivatedTime == nil {
		t.Fatalf("wait=%s image=%+v, want activated", wait, plan.Status.Image)
	}
}

func TestKarpenterPublishJobFailureFailsThePlan(t *testing.T) {
	ctx := context.Background()
	spec := patchv1alpha1.PatchPlanSpec{Groups: map[string]patchv1alpha1.GroupSpec{"k": karpenterGroup}, Strategy: patchv1alpha1.StrategySpec{Order: []string{"k"}}}
	plan := testPlan(spec)
	name := hookJobName("plan", "image", "amd64")
	failed := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}},
	}
	rollout, _ := scheduling.Resolve([]corev1.Node{testNode("k-1", "pool", "k", corev1.LabelArchStable, "amd64")}, spec)
	r := testReconciler(t, plan, failed)
	r.Provisioners = map[string]provisioner.Provisioner{patchv1alpha1.ProvisionerKarpenter: &fakeProvisioner{held: map[string]bool{"k-1": true}}}
	r.ImagePublisher = &ImagePublisher{ClusterName: "prod"}

	if wait, err := r.activateImage(ctx, plan, rollout, nil); err != nil || wait == 0 {
		t.Fatalf("wait=%s err=%v", wait, err)
	}
	if plan.Status.Phase != patchv1alpha1.PatchPhaseFailed || !strings.Contains(plan.Status.Message, "delete the Job to retry") {
		t.Fatalf("phase=%s message=%q", plan.Status.Phase, plan.Status.Message)
	}
}

// karpenterJob turns the harness job into one of a karpenter group in phase.
func (h *jobHarness) karpenterJob(phase patchv1alpha1.PatchJobPhase, released time.Time) *fakeProvisioner {
	h.t.Helper()
	update(h, &patchv1alpha1.PatchPlan{}, "plan", func(p *patchv1alpha1.PatchPlan) {
		p.Spec.Groups = map[string]patchv1alpha1.GroupSpec{"k": karpenterGroup}
	})
	update(h, &patchv1alpha1.PatchJob{}, "job", func(j *patchv1alpha1.PatchJob) { j.Spec.Group = "k" })
	job := h.job()
	job.Status.Phase = phase
	if !released.IsZero() {
		job.Status.ReleaseTime = &metav1.Time{Time: released}
	}
	if err := h.r.Status().Update(context.Background(), job); err != nil {
		h.t.Fatal(err)
	}
	fp := &fakeProvisioner{held: map[string]bool{"n1": true}, state: provisioner.Waiting}
	h.r.Provisioners = map[string]provisioner.Provisioner{patchv1alpha1.ProvisionerKarpenter: fp}
	return fp
}

func TestKarpenterNodeIsReleasedAndCompletesOnceReplaced(t *testing.T) {
	h := newJobHarness(t, "v1.10.0")
	fp := h.karpenterJob(patchv1alpha1.PatchJobPhaseReleasing, time.Time{})

	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseWaitingForReplacement)
	if fp.held["n1"] || h.job().Status.ReleaseTime == nil {
		t.Fatalf("held=%v releaseTime=%v, want released and stamped", fp.held, h.job().Status.ReleaseTime)
	}
	fp.state = provisioner.Replacing
	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseWaitingForReplacement)
	fp.state = provisioner.Gone
	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseCompleted)
}

func TestKarpenterReplaceTimeoutHoldsTheNodeAgain(t *testing.T) {
	h := newJobHarness(t, "v1.10.0")
	fp := h.karpenterJob(patchv1alpha1.PatchJobPhaseWaitingForReplacement, time.Now().Add(-2*time.Minute))
	delete(fp.held, "n1")

	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseFailed)
	if !fp.held["n1"] {
		t.Fatal("want the node held again before the job fails")
	}
}

func TestKarpenterNodeGoneBeforeReleaseCompletes(t *testing.T) {
	h := newJobHarness(t, "v1.10.0")
	fp := h.karpenterJob(patchv1alpha1.PatchJobPhaseHealthGate, time.Time{})
	fp.state = provisioner.Gone

	h.wantPhase(h.step(), patchv1alpha1.PatchJobPhaseCompleted)
	if msg := h.job().Status.Message; msg != "node replaced outside the plan" {
		t.Fatalf("message = %q", msg)
	}
}

func TestReleaseHoldsOnCompletionOnlyTouchesOwnedNodes(t *testing.T) {
	spec := patchv1alpha1.PatchPlanSpec{Groups: map[string]patchv1alpha1.GroupSpec{"k": karpenterGroup}, Strategy: patchv1alpha1.StrategySpec{Order: []string{"k"}}}
	plan := testPlan(spec)
	plan.Labels = map[string]string{patchv1alpha1.LabelParentPlan: "auto"}
	plan.Status.Phase = patchv1alpha1.PatchPhaseCompleted
	mine, other := testNode("mine", patchv1alpha1.LabelHeldBy, "auto"), testNode("other", patchv1alpha1.LabelHeldBy, "someone")
	fp := &fakeProvisioner{held: map[string]bool{}}
	r := testReconciler(t, plan, &mine, &other)
	r.Provisioners = map[string]provisioner.Provisioner{patchv1alpha1.ProvisionerKarpenter: fp}
	rollout, _ := scheduling.Resolve(nil, spec)

	if err := r.releaseHolds(context.Background(), plan, rollout); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fp.unheld, []string{"mine"}) {
		t.Fatalf("unheld = %v, want only the node held by the template", fp.unheld)
	}
}

func TestCheckProvisionersDetectsTheSchematicAndRejectsUnsupportedTargets(t *testing.T) {
	spec := patchv1alpha1.PatchPlanSpec{
		Target:   patchv1alpha1.TargetSpec{TalosVersion: "v1.12.3", Source: "factory", Installer: "aws"},
		Groups:   map[string]patchv1alpha1.GroupSpec{"k": karpenterGroup},
		Strategy: patchv1alpha1.StrategySpec{Order: []string{"k"}},
	}
	k1, k2 := testNode("k-1", "pool", "k"), testNode("k-2", "pool", "k")
	k1.Spec.ProviderID, k2.Spec.ProviderID = "aws:///eu-west-1a/i-1", "aws:///eu-west-1a/i-2"
	rollout, _ := scheduling.Resolve([]corev1.Node{k1, k2}, spec)
	r := testReconciler(t)
	r.Provisioners = map[string]provisioner.Provisioner{patchv1alpha1.ProvisionerKarpenter: &fakeProvisioner{}}
	r.ImagePublisher = &ImagePublisher{ClusterName: "prod"}
	check := func(spec patchv1alpha1.PatchPlanSpec, probes ...nodeProbe) (string, *preflightResult) {
		res := &preflightResult{}
		return r.checkProvisioners(context.Background(), testPlan(spec), rollout, probes, res), res
	}

	schematic, res := check(spec, nodeProbe{node: "k-1", schematicID: "s1"}, nodeProbe{node: "k-2", schematicID: "s1"})
	if schematic != "s1" || len(res.failures) != 0 {
		t.Fatalf("schematic=%q failures=%v, want s1 detected", schematic, res.failures)
	}
	if _, res := check(spec, nodeProbe{node: "k-1", schematicID: "s1"}, nodeProbe{node: "k-2", schematicID: "s2"}); len(res.failures) != 1 ||
		!strings.Contains(res.failures[0].message, "set target.schematicID") {
		t.Fatalf("failures = %v, want differing schematics rejected", res.failures)
	}
	ghcr := spec
	ghcr.Target.Source, ghcr.Target.SchematicID = "ghcr", "explicit"
	if schematic, res := check(ghcr); schematic != "explicit" || len(res.failures) != 1 || !strings.Contains(res.failures[0].message, "source factory") {
		t.Fatalf("schematic=%q failures=%v, want only the source rejected", schematic, res.failures)
	}
}
