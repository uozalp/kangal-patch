package controllers

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/scheduling"
)

func TestScheduleNodesWaitsForGroupHealthChecks(t *testing.T) {
	check := patchv1alpha1.HealthCheck{
		Description: "db ready",
		APIVersion:  "apps/v1",
		Kind:        "Deployment",
		Namespace:   "db",
		Name:        "postgres",
		Expr:        "status.readyReplicas == spec.replicas",
	}
	spec := patchv1alpha1.PatchPlanSpec{
		Groups: map[string]patchv1alpha1.GroupSpec{"workers": {
			Concurrency:  1,
			HealthChecks: []patchv1alpha1.HealthCheck{check},
			HealthGate:   &patchv1alpha1.HealthGateSpec{Timeout: &metav1.Duration{Duration: time.Minute}},
		}},
		Strategy: patchv1alpha1.StrategySpec{Order: []string{"workers"}},
	}
	plan := testPlan(spec)
	rollout, err := scheduling.Resolve([]corev1.Node{testNode("w-1")}, spec)
	if err != nil {
		t.Fatal(err)
	}
	replicas := int32(2)
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "postgres", Namespace: "db"},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
		Status:     appsv1.DeploymentStatus{ReadyReplicas: 1},
	}
	r := testReconciler(t, plan, deploy)
	ctx := context.Background()
	schedule := func() ctrl.Result {
		t.Helper()
		res, err := r.scheduleNodes(ctx, plan, rollout, map[string]*patchv1alpha1.PatchJob{}, map[string]int{})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Failing: nothing is scheduled, the plan says why and re-checks after the minimum interval.
	if res := schedule(); res.RequeueAfter != healthCheckMinInterval {
		t.Fatalf("requeue = %s, want %s", res.RequeueAfter, healthCheckMinInterval)
	}
	if got := listJobNodes(t, r); len(got) != 0 {
		t.Fatalf("jobs = %v, want none while the check fails", got)
	}
	if !strings.HasPrefix(plan.Status.Message, "HealthChecking: workers/db ready") || len(plan.Status.HealthChecks) != 1 || plan.Status.HealthChecks[0].Passing {
		t.Fatalf("status = %q %+v, want a failing check", plan.Status.Message, plan.Status.HealthChecks)
	}

	// Failing longer than the group's healthGate.timeout counts once as a failure and restarts the wait.
	plan.Status.HealthChecks[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * time.Minute))
	schedule()
	schedule()
	if plan.Status.HealthCheckFailures != 1 {
		t.Fatalf("healthCheckFailures = %d, want 1", plan.Status.HealthCheckFailures)
	}

	// Passing: the node is scheduled.
	deploy.Status.ReadyReplicas = 2
	if err := r.Status().Update(ctx, deploy); err != nil {
		t.Fatal(err)
	}
	schedule()
	if got := listJobNodes(t, r); !slices.Equal(got, []string{"w-1"}) {
		t.Fatalf("jobs = %v, want [w-1]", got)
	}
	if !plan.Status.HealthChecks[0].Passing {
		t.Fatalf("check status = %+v, want passing", plan.Status.HealthChecks[0])
	}
}

func TestDescribeFailuresSeparatesHealthCheckTimeouts(t *testing.T) {
	plan := testPlan(patchv1alpha1.PatchPlanSpec{})
	plan.Status.HealthCheckFailures = 1
	if got, want := describeFailures(plan, 3), "2 failed node(s), 1 health check timeout(s)"; got != want {
		t.Fatalf("describeFailures = %q, want %q", got, want)
	}
}
