package controllers

import (
	"context"
	"regexp"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
)

// hookPlan returns a plan whose preflight has passed, so reconcileRollout goes straight to scheduling.
func hookPlan(spec patchv1alpha1.PatchPlanSpec) *patchv1alpha1.PatchPlan {
	plan := testPlan(spec)
	plan.Status.Conditions = []metav1.Condition{{Type: patchv1alpha1.ConditionPreflightPassed, Status: metav1.ConditionTrue, Reason: "Passed"}}
	return plan
}

func reconcileHooks(t *testing.T, r *PatchPlanReconciler, plan *patchv1alpha1.PatchPlan) {
	t.Helper()
	if _, err := r.reconcileRollout(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
}

func hookJobs(t *testing.T, r *PatchPlanReconciler) []batchv1.Job {
	t.Helper()
	var jobs batchv1.JobList
	if err := r.List(context.Background(), &jobs, client.InNamespace(testNamespace)); err != nil {
		t.Fatal(err)
	}
	return jobs.Items
}

// finishHookJob sets the outcome condition the Job controller would set.
func finishHookJob(t *testing.T, r *PatchPlanReconciler, plan *patchv1alpha1.PatchPlan, group string, stage patchv1alpha1.HookStage, name string, outcome batchv1.JobConditionType) {
	t.Helper()
	ctx := context.Background()
	var job batchv1.Job
	if err := r.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: hookJobName(plan.Name, group, stage, name)}, &job); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: outcome, Status: corev1.ConditionTrue, Reason: "Test"})
	if err := r.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
}

func TestPlanPreHookFailureFailsPlanAndRunsPostHooks(t *testing.T) {
	plan := hookPlan(patchv1alpha1.PatchPlanSpec{Hooks: &patchv1alpha1.HooksSpec{
		Pre:  []patchv1alpha1.Hook{{Name: "pause-ci", Image: "tool"}, {Name: "backup", Image: "tool"}},
		Post: []patchv1alpha1.Hook{{Name: "resume-ci", Image: "tool"}},
	}})
	node := testNode("w-1")
	r := testReconciler(t, plan, &node)

	reconcileHooks(t, r, plan)
	jobs := hookJobs(t, r)
	if len(jobs) != 1 || plan.Status.Phase != patchv1alpha1.PatchPhasePreHooks {
		t.Fatalf("jobs=%d phase=%s, want only the first pre hook running", len(jobs), plan.Status.Phase)
	}
	pod := jobs[0].Spec.Template.Spec
	if !*pod.SecurityContext.RunAsNonRoot || !*pod.Containers[0].SecurityContext.ReadOnlyRootFilesystem ||
		pod.Containers[0].SecurityContext.Capabilities.Drop[0] != "ALL" || *jobs[0].Spec.ActiveDeadlineSeconds != 600 {
		t.Fatalf("hook Job is not hardened or bounded: %+v", jobs[0].Spec)
	}

	// Still running: nothing new is started, as after an operator restart.
	reconcileHooks(t, r, plan)
	if n := len(hookJobs(t, r)); n != 1 {
		t.Fatalf("jobs = %d, want 1", n)
	}

	finishHookJob(t, r, plan, "", patchv1alpha1.HookPre, "pause-ci", batchv1.JobComplete)
	reconcileHooks(t, r, plan)
	finishHookJob(t, r, plan, "", patchv1alpha1.HookPre, "backup", batchv1.JobFailed)
	reconcileHooks(t, r, plan)
	reconcileHooks(t, r, plan)

	if plan.Status.Phase != patchv1alpha1.PatchPhaseFailed || !strings.Contains(plan.Status.Message, "pre hook backup failed") {
		t.Fatalf("phase=%s message=%q, want Failed by the backup hook", plan.Status.Phase, plan.Status.Message)
	}
	if got := listJobNodes(t, r); len(got) != 0 {
		t.Fatalf("PatchJobs = %v, want none after a failed pre hook", got)
	}
	if findHookStatus(plan.Status.Hooks, "", patchv1alpha1.HookPost, "resume-ci") == nil {
		t.Fatalf("hooks = %+v, want the post hook started", plan.Status.Hooks)
	}
}

func TestHookNamespaceResolution(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed []string
		hookNS  string
		want    string
		wantErr string
	}{
		{"none allowed rejects a hook without a namespace", nil, "", "", "no hook namespace is allowed"},
		{"none allowed rejects the operator namespace", nil, testNamespace, "", "no hook namespace is allowed"},
		{"the operator namespace is allowed when the admin lists it", []string{testNamespace}, "", testNamespace, ""},
		{"a single namespace is the default", []string{"hooks-a"}, "", "hooks-a", ""},
		{"several allowed: the hook picks one", []string{"hooks-a", "hooks-b"}, "hooks-b", "hooks-b", ""},
		{"several allowed: omitting it is an error, not the first entry", []string{"hooks-a", "hooks-b"}, "", "", "namespace is required, allowed: hooks-a, hooks-b"},
		{"several allowed: another namespace is rejected", []string{"hooks-a", "hooks-b"}, "kube-system", "", `"kube-system" is not allowed`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &PatchPlanReconciler{Namespace: testNamespace, HookNamespaces: tc.allowed}
			got, err := r.hookNamespace(&patchv1alpha1.Hook{Name: "h", Namespace: tc.hookNS})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("namespace = %q, err = %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestHookRunsInItsNamespaceAndIsObservedThere(t *testing.T) {
	plan := hookPlan(patchv1alpha1.PatchPlanSpec{Hooks: &patchv1alpha1.HooksSpec{
		Pre: []patchv1alpha1.Hook{{Name: "backup", Image: "tool", Namespace: "hooks-a"}},
	}})
	node := testNode("w-1")
	r := testReconciler(t, plan, &node)
	r.HookNamespaces = []string{"hooks-a", "hooks-b"}
	ctx := context.Background()

	reconcileHooks(t, r, plan)
	if n := len(hookJobs(t, r)); n != 0 {
		t.Fatalf("%d Job(s) in the operator namespace, want none", n)
	}
	var job batchv1.Job
	key := types.NamespacedName{Namespace: "hooks-a", Name: hookJobName(plan.Name, "", patchv1alpha1.HookPre, "backup")}
	if err := r.Get(ctx, key, &job); err != nil {
		t.Fatalf("hook Job not in hooks-a: %v", err)
	}
	if st := findHookStatus(plan.Status.Hooks, "", patchv1alpha1.HookPre, "backup"); st.Namespace != "hooks-a" {
		t.Fatalf("recorded namespace = %q, want hooks-a", st.Namespace)
	}

	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue})
	if err := r.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
	reconcileHooks(t, r, plan)
	if st := findHookStatus(plan.Status.Hooks, "", patchv1alpha1.HookPre, "backup"); st.Phase != patchv1alpha1.HookSucceeded {
		t.Fatalf("hook phase = %s (%s), want Succeeded once its Job in hooks-a completed", st.Phase, st.Message)
	}
}

func TestHookRunningInANamespaceThatIsNoLongerAllowedFails(t *testing.T) {
	plan := hookPlan(patchv1alpha1.PatchPlanSpec{Hooks: &patchv1alpha1.HooksSpec{
		Pre: []patchv1alpha1.Hook{{Name: "backup", Image: "tool"}},
	}})
	node := testNode("w-1")
	r := testReconciler(t, plan, &node)
	reconcileHooks(t, r, plan)

	r.HookNamespaces = nil
	reconcileHooks(t, r, plan)
	st := findHookStatus(plan.Status.Hooks, "", patchv1alpha1.HookPre, "backup")
	if st.Phase != patchv1alpha1.HookFailed || !strings.Contains(st.Message, "no longer allowed") {
		t.Fatalf("hook = %s (%s), want Failed instead of waiting for a Job it cannot observe", st.Phase, st.Message)
	}
}

func TestHookWithoutNamespaceIsRejectedWhenSeveralAreAllowed(t *testing.T) {
	plan := hookPlan(patchv1alpha1.PatchPlanSpec{Hooks: &patchv1alpha1.HooksSpec{
		Pre:  []patchv1alpha1.Hook{{Name: "pause-ci", Image: "tool"}},
		Post: []patchv1alpha1.Hook{{Name: "resume-ci", Image: "tool", Namespace: "hooks-a"}},
	}})
	node := testNode("w-1")
	r := testReconciler(t, plan, &node)
	r.HookNamespaces = []string{"hooks-a", "hooks-b"}

	reconcileHooks(t, r, plan)
	reconcileHooks(t, r, plan)
	reconcileHooks(t, r, plan)

	st := findHookStatus(plan.Status.Hooks, "", patchv1alpha1.HookPre, "pause-ci")
	if st == nil || st.Phase != patchv1alpha1.HookFailed || !strings.Contains(st.Message, "namespace is required") {
		t.Fatalf("pre hook status = %+v, want Failed because its namespace is missing", st)
	}
	if plan.Status.Phase != patchv1alpha1.PatchPhaseFailed {
		t.Fatalf("phase = %s, want Failed", plan.Status.Phase)
	}
	if n := len(hookJobs(t, r)); n != 0 {
		t.Fatalf("%d Job(s) in the operator namespace, want none", n)
	}
	if post := findHookStatus(plan.Status.Hooks, "", patchv1alpha1.HookPost, "resume-ci"); post == nil || post.Namespace != "hooks-a" {
		t.Fatalf("post hook = %+v, want it started in hooks-a", post)
	}
}

func TestCheckHookNamespacesFailsPreflight(t *testing.T) {
	r := &PatchPlanReconciler{Namespace: testNamespace, HookNamespaces: []string{"hooks-a", "hooks-b"}}
	spec := &patchv1alpha1.PatchPlanSpec{
		Hooks: &patchv1alpha1.HooksSpec{Pre: []patchv1alpha1.Hook{{Name: "ok", Image: "tool", Namespace: "hooks-a"}}},
		Groups: map[string]patchv1alpha1.GroupSpec{"database": {Hooks: &patchv1alpha1.HooksSpec{
			Pre:  []patchv1alpha1.Hook{{Name: "snapshot", Image: "tool"}},
			Post: []patchv1alpha1.Hook{{Name: "verify", Image: "tool", Namespace: "kube-system"}},
		}}},
	}

	res := &preflightResult{}
	r.checkHookNamespaces(spec, res)
	if len(res.failures) != 2 || res.failures[0].reason != reasonInvalidHookNamespace {
		t.Fatalf("failures = %+v, want two InvalidHookNamespace", res.failures)
	}
	if m := res.failures[0].message + res.failures[1].message; !strings.Contains(m, "snapshot (group database, pre)") || !strings.Contains(m, "verify (group database, post)") {
		t.Fatalf("messages %q do not name the hooks", m)
	}

	spec.Groups["database"].Hooks.Pre[0].Namespace = "hooks-b"
	spec.Groups["database"].Hooks.Post[0].Namespace = "hooks-b"
	res = &preflightResult{}
	r.checkHookNamespaces(spec, res)
	if len(res.failures) != 0 || len(res.passed) != 1 {
		t.Fatalf("failures = %+v passed = %v, want a pass", res.failures, res.passed)
	}
}

// lagJobCache hides Jobs from cached reads, as an informer that has not seen them yet.
type lagJobCache struct{ client.Client }

func (c lagJobCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*batchv1.Job); ok {
		return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestHookJobMissingFromCacheIsNotReportedDeleted(t *testing.T) {
	plan := hookPlan(patchv1alpha1.PatchPlanSpec{Hooks: &patchv1alpha1.HooksSpec{
		Pre: []patchv1alpha1.Hook{{Name: "backup", Image: "tool"}},
	}})
	node := testNode("w-1")
	r := testReconciler(t, plan, &node)
	reconcileHooks(t, r, plan)

	r.Client = lagJobCache{r.Client}
	reconcileHooks(t, r, plan)
	if st := findHookStatus(plan.Status.Hooks, "", patchv1alpha1.HookPre, "backup"); st.Phase != patchv1alpha1.HookRunning {
		t.Fatalf("hook phase = %s (%s), want Running while the Job exists", st.Phase, st.Message)
	}
}

func TestGroupPreHookFailureStopsGroupAndRolloutContinues(t *testing.T) {
	plan := hookPlan(patchv1alpha1.PatchPlanSpec{
		Groups: map[string]patchv1alpha1.GroupSpec{
			"database": {
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"workload": "database"}},
				Hooks: &patchv1alpha1.HooksSpec{
					Pre:  []patchv1alpha1.Hook{{Name: "snapshot", Image: "tool"}},
					Post: []patchv1alpha1.Hook{{Name: "cleanup", Image: "tool"}},
				},
			},
		},
		Strategy:      patchv1alpha1.StrategySpec{Order: []string{"database", "workers"}},
		FailurePolicy: patchv1alpha1.FailurePolicySpec{Type: patchv1alpha1.FailurePolicyHalt, MaxFailures: 2},
	})
	db, w := testNode("db-1", "workload", "database"), testNode("w-1")
	r := testReconciler(t, plan, &db, &w)

	reconcileHooks(t, r, plan)
	finishHookJob(t, r, plan, "database", patchv1alpha1.HookPre, "snapshot", batchv1.JobFailed)
	reconcileHooks(t, r, plan)
	reconcileHooks(t, r, plan)

	// The group's post hook runs before the next group starts.
	if got := listJobNodes(t, r); len(got) != 0 {
		t.Fatalf("PatchJobs = %v, want none while the database post hook runs", got)
	}
	finishHookJob(t, r, plan, "database", patchv1alpha1.HookPost, "cleanup", batchv1.JobComplete)
	reconcileHooks(t, r, plan)
	if got := listJobNodes(t, r); len(got) != 1 || got[0] != "w-1" {
		t.Fatalf("PatchJobs = %v, want only w-1: the database group is stopped", got)
	}

	var job patchv1alpha1.PatchJob
	if err := r.Get(context.Background(), types.NamespacedName{Name: "plan-w-1"}, &job); err != nil {
		t.Fatal(err)
	}
	job.Status.Phase = patchv1alpha1.PatchJobPhaseCompleted
	if err := r.Status().Update(context.Background(), &job); err != nil {
		t.Fatal(err)
	}
	reconcileHooks(t, r, plan)
	if plan.Status.Phase != patchv1alpha1.PatchPhaseCompleted {
		t.Fatalf("phase = %s (%s), want Completed without the stopped group's node", plan.Status.Phase, plan.Status.Message)
	}
	if !strings.Contains(describeFailures(plan, 1), "1 group(s) stopped") {
		t.Fatalf("failures = %q", describeFailures(plan, 1))
	}
}

func TestSkipAfterPreHooksDropsCheckOncePreHooksStarted(t *testing.T) {
	plan := testPlan(patchv1alpha1.PatchPlanSpec{HealthChecks: []patchv1alpha1.HealthCheck{
		{Description: "storage", SkipAfterPreHooks: true}, {Description: "db"},
	}})
	if n := len(activeHealthChecks(plan, "workers")); n != 2 {
		t.Fatalf("checks before pre hooks = %d, want 2", n)
	}
	plan.Status.Hooks = []patchv1alpha1.HookStatus{{Group: "other", Stage: patchv1alpha1.HookPre, Name: "x"}}
	if n := len(activeHealthChecks(plan, "workers")); n != 2 {
		t.Fatalf("checks after another group's pre hook = %d, want 2", n)
	}
	plan.Status.Hooks[0].Group = "workers"
	if checks := activeHealthChecks(plan, "workers"); len(checks) != 1 || checks[0].Description != "db" {
		t.Fatalf("checks after the group's pre hook = %+v, want only db", checks)
	}
}

func TestHookJobNameIsValidAndUnique(t *testing.T) {
	valid := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	long := strings.Repeat("plan", 20)
	names := map[string]bool{}
	for _, n := range []string{
		hookJobName("plan", "", patchv1alpha1.HookPre, "backup"),
		hookJobName("plan", "controlPlane", patchv1alpha1.HookPre, "backup"),
		hookJobName("plan", "controlplane", patchv1alpha1.HookPre, "backup"),
		hookJobName(long, "group", patchv1alpha1.HookPost, "backup"),
		hookJobName(long, "group", patchv1alpha1.HookPost, "backup2"),
	} {
		if len(n) > 63 || !valid.MatchString(n) || names[n] {
			t.Fatalf("invalid or duplicate Job name %q", n)
		}
		names[n] = true
	}
}
