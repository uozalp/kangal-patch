package controllers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/scheduling"
)

type fakePuller struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakePuller) pull(_ context.Context, plan *patchv1alpha1.PatchPlan, node *corev1.Node) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, node.Name)
	return "factory.talos.dev/metal-installer/abc:" + plan.Spec.Target.TalosVersion, "", f.err
}

func (f *fakePuller) pulled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// waitForPulls blocks until no background pull is running.
func waitForPulls(t *testing.T, r *PatchPlanReconciler) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		r.prePulls.mu.Lock()
		running := false
		for _, p := range r.prePulls.pulls {
			running = running || p.running
		}
		r.prePulls.mu.Unlock()
		if !running {
			return
		}
	}
	t.Fatal("pulls still running")
}

type prePullHarness struct {
	t       *testing.T
	r       *PatchPlanReconciler
	plan    *patchv1alpha1.PatchPlan
	rollout *scheduling.Rollout
	puller  *fakePuller
}

func newPrePullHarness(t *testing.T, prePull *patchv1alpha1.PrePullSpec) *prePullHarness {
	t.Helper()
	spec := patchv1alpha1.PatchPlanSpec{
		Target:   patchv1alpha1.TargetSpec{TalosVersion: "v1.11.0"},
		PrePull:  prePull,
		Groups:   map[string]patchv1alpha1.GroupSpec{"db": {Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"workload": "database"}}, Concurrency: 1}},
		Strategy: patchv1alpha1.StrategySpec{Order: []string{"db", "workers"}},
	}
	nodes := []corev1.Node{testNode("db-1", "workload", "database"), testNode("w-1"), testNode("w-2")}
	for i := range nodes {
		nodes[i].UID = types.UID("uid-" + nodes[i].Name)
	}
	rollout, err := scheduling.Resolve(nodes, spec)
	if err != nil {
		t.Fatal(err)
	}
	plan := testPlan(spec)
	r := testReconciler(t, plan)
	f := &fakePuller{}
	r.PullImage = f.pull
	return &prePullHarness{t: t, r: r, plan: plan, rollout: rollout, puller: f}
}

// round runs one scheduling round and waits for the pulls it started.
func (h *prePullHarness) round() {
	h.t.Helper()
	if _, err := h.r.scheduleNodes(context.Background(), h.plan, h.rollout, map[string]*patchv1alpha1.PatchJob{}, map[string]int{}); err != nil {
		h.t.Fatal(err)
	}
	waitForPulls(h.t, h.r)
}

func (h *prePullHarness) setPull(node string, mutate func(*prePull)) {
	h.r.prePulls.mu.Lock()
	defer h.r.prePulls.mu.Unlock()
	mutate(h.r.prePulls.pulls["plan/uid-"+node])
}

func TestPrePullGatesSchedulingUntilEveryNodeHasTheImage(t *testing.T) {
	h := newPrePullHarness(t, &patchv1alpha1.PrePullSpec{Concurrency: 1})

	// Concurrency 1: one pull per round, nothing scheduled meanwhile.
	for i := 1; i <= 3; i++ {
		h.round()
		if got := len(h.puller.pulled()); got != i {
			t.Fatalf("round %d: %d pulls started, want %d", i, got, i)
		}
		if jobs := listJobNodes(t, h.r); len(jobs) != 0 {
			t.Fatalf("round %d: jobs %v created while pulling", i, jobs)
		}
		if h.plan.Status.Phase != patchv1alpha1.PatchPhasePrePulling {
			t.Fatalf("round %d: phase %q, want PrePulling", i, h.plan.Status.Phase)
		}
	}

	h.round() // collects the last result
	if len(h.plan.Status.PrePulledNodes) != 3 || h.plan.Status.PrePulledNodes[2].Result != patchv1alpha1.PrePullPulled {
		t.Fatalf("prePulledNodes = %+v, want 3 Pulled", h.plan.Status.PrePulledNodes)
	}

	h.round()
	if jobs := listJobNodes(t, h.r); !slices.Equal(jobs, []string{"db-1"}) {
		t.Fatalf("jobs = %v, want [db-1] once every node has the image", jobs)
	}
	if h.plan.Status.Phase != patchv1alpha1.PatchPhaseInProgress {
		t.Fatalf("phase = %q, want InProgress", h.plan.Status.Phase)
	}
	if got := h.puller.pulled(); len(got) != 3 {
		t.Fatalf("pulls = %v, want each node pulled once", got)
	}
}

func TestPrePullRetriesThenGivesUpAsAFailure(t *testing.T) {
	h := newPrePullHarness(t, &patchv1alpha1.PrePullSpec{Mode: patchv1alpha1.PrePullPerGroup})
	h.puller.err = errors.New("registry down")

	h.round()
	h.round() // backoff: no second attempt yet, the error is shown
	if got := h.puller.pulled(); !slices.Equal(got, []string{"db-1"}) {
		t.Fatalf("pulls = %v, want only db-1 (perGroup) and no retry before the backoff", got)
	}
	if !strings.Contains(h.plan.Status.Message, "retrying: db-1: registry down") {
		t.Fatalf("message = %q, want the last error", h.plan.Status.Message)
	}

	// Backoff elapsed: retried.
	h.setPull("db-1", func(p *prePull) { p.nextTry = time.Now() })
	h.round()
	if got := len(h.puller.pulled()); got != 2 {
		t.Fatalf("%d attempts, want a retry after the backoff", got)
	}

	// Failing longer than the timeout: given up, counted, and the node is no longer held.
	h.setPull("db-1", func(p *prePull) { p.start = time.Now().Add(-patchv1alpha1.DefaultPrePullTimeout) })
	h.round()
	if n := prePullFailures(&h.plan.Status); n != 1 {
		t.Fatalf("prePullFailures = %d, want 1 (status %+v)", n, h.plan.Status.PrePulledNodes)
	}
	if jobs := listJobNodes(t, h.r); len(jobs) != 0 {
		t.Fatalf("jobs = %v created in the round that recorded the failure; failurePolicy must see it first", jobs)
	}
	h.round()
	if jobs := listJobNodes(t, h.r); !slices.Equal(jobs, []string{"db-1"}) {
		t.Fatalf("jobs = %v, want db-1 scheduled after the failure was recorded", jobs)
	}
}

func TestPrePullDisabledSchedulesRightAway(t *testing.T) {
	disabled := false
	h := newPrePullHarness(t, &patchv1alpha1.PrePullSpec{Enabled: &disabled})
	h.round()
	if jobs := listJobNodes(t, h.r); !slices.Equal(jobs, []string{"db-1"}) || len(h.puller.pulled()) != 0 {
		t.Fatalf("jobs = %v, pulls = %v, want db-1 scheduled without pulls", jobs, h.puller.pulled())
	}
}
