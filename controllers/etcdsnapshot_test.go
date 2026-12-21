package controllers

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/scheduling"
	"github.com/uozalp/kangal-patch/internal/snapshotstore"
)

type fakeSnapshotTaker struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakeSnapshotTaker) take(_ context.Context, plan *patchv1alpha1.PatchPlan, source *corev1.Node) (patchv1alpha1.EtcdSnapshotStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, source.Name)
	if f.err != nil {
		return patchv1alpha1.EtcdSnapshotStatus{}, f.err
	}
	return patchv1alpha1.EtcdSnapshotStatus{
		State: patchv1alpha1.EtcdSnapshotSucceeded, Bucket: "b", Key: "c/" + plan.Name + "/x.snapshot", Size: 1 << 20, SHA256: "abc",
		TakenAt: &metav1.Time{Time: time.Now()}, Node: source.Name,
	}, nil
}

func (f *fakeSnapshotTaker) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type snapshotHarness struct {
	t       *testing.T
	r       *PatchPlanReconciler
	plan    *patchv1alpha1.PatchPlan
	rollout *scheduling.Rollout
	taker   *fakeSnapshotTaker
}

func newSnapshotHarness(t *testing.T, order []string, nodes []corev1.Node, mutate func(*patchv1alpha1.PatchPlanSpec)) *snapshotHarness {
	t.Helper()
	spec := patchv1alpha1.PatchPlanSpec{
		Target:       patchv1alpha1.TargetSpec{TalosVersion: "v1.11.0"},
		Strategy:     patchv1alpha1.StrategySpec{Order: order},
		PrePull:      &patchv1alpha1.PrePullSpec{Enabled: new(bool)},
		EtcdSnapshot: &patchv1alpha1.EtcdSnapshotSpec{Enabled: true, ClusterName: "c", S3: patchv1alpha1.EtcdSnapshotS3{Bucket: "b"}},
	}
	if mutate != nil {
		mutate(&spec)
	}
	rollout, err := scheduling.Resolve(nodes, spec)
	if err != nil {
		t.Fatal(err)
	}
	plan := testPlan(spec)
	r := testReconciler(t, plan)
	taker := &fakeSnapshotTaker{}
	r.TakeEtcdSnapshot = taker.take
	return &snapshotHarness{t: t, r: r, plan: plan, rollout: rollout, taker: taker}
}

// round runs one scheduling round and waits for the snapshot attempt it started.
func (h *snapshotHarness) round() {
	h.t.Helper()
	if _, err := h.r.scheduleNodes(context.Background(), h.plan, h.rollout, map[string]*patchv1alpha1.PatchJob{}, map[string]int{}); err != nil {
		h.t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		h.r.etcdSnapshots.mu.Lock()
		running := h.r.etcdSnapshots.runs[h.plan.Name] != nil && h.r.etcdSnapshots.runs[h.plan.Name].running
		h.r.etcdSnapshots.mu.Unlock()
		if !running {
			return
		}
	}
	h.t.Fatal("snapshot still running")
}

func controlPlaneNodes() []corev1.Node {
	return []corev1.Node{testNode("cp-1", cpLabel, ""), testNode("cp-2", cpLabel, "")}
}

func TestEtcdSnapshotIsTakenBeforeTheFirstControlPlaneNode(t *testing.T) {
	h := newSnapshotHarness(t, []string{"controlPlane"}, controlPlaneNodes(), nil)

	h.round()
	if h.plan.Status.Phase != patchv1alpha1.PatchPhaseSnapshottingEtcd || len(listJobNodes(t, h.r)) != 0 {
		t.Fatalf("phase %q, jobs %v: want SnapshottingEtcd and no job while the snapshot runs", h.plan.Status.Phase, listJobNodes(t, h.r))
	}

	h.round()
	if jobs := listJobNodes(t, h.r); !slices.Equal(jobs, []string{"cp-1"}) {
		t.Fatalf("jobs = %v, want [cp-1] once the snapshot succeeded", jobs)
	}
	st := h.plan.Status.EtcdSnapshot
	if st == nil || st.State != patchv1alpha1.EtcdSnapshotSucceeded || st.Key == "" || st.SHA256 != "abc" || st.TakenAt == nil {
		t.Fatalf("status.etcdSnapshot = %+v", st)
	}
	if h.plan.Status.Phase != patchv1alpha1.PatchPhaseInProgress || h.taker.count() != 1 {
		t.Fatalf("phase %q, %d snapshots", h.plan.Status.Phase, h.taker.count())
	}
}

func TestEtcdSnapshotIsSkippedForWorkersOnlyPlans(t *testing.T) {
	h := newSnapshotHarness(t, []string{"workers"}, []corev1.Node{testNode("w-1")}, nil)

	h.round()
	if jobs := listJobNodes(t, h.r); !slices.Equal(jobs, []string{"w-1"}) || h.taker.count() != 0 {
		t.Fatalf("jobs = %v, %d snapshots, want the worker scheduled without a snapshot", jobs, h.taker.count())
	}
}

func TestEtcdSnapshotFailureBlocksControlPlaneScheduling(t *testing.T) {
	h := newSnapshotHarness(t, []string{"controlPlane"}, controlPlaneNodes(), func(s *patchv1alpha1.PatchPlanSpec) {
		s.EtcdSnapshot.Timeout = &metav1.Duration{Duration: time.Millisecond}
	})
	h.taker.err = errors.New("AccessDenied")

	h.round() // the attempt fails
	time.Sleep(5 * time.Millisecond)
	h.round() // the timeout has passed: given up
	st := h.plan.Status
	if st.EtcdSnapshot == nil || st.EtcdSnapshot.State != patchv1alpha1.EtcdSnapshotFailed || st.EtcdSnapshotFailures != 1 {
		t.Fatalf("status = %+v, failures %d, want Failed counted once", st.EtcdSnapshot, st.EtcdSnapshotFailures)
	}
	if jobs := listJobNodes(t, h.r); len(jobs) != 0 {
		t.Fatalf("jobs = %v, want none without a snapshot", jobs)
	}
}

func TestEtcdSnapshotIsRetakenWhenStale(t *testing.T) {
	for name, tc := range map[string]struct {
		age       time.Duration
		snapshots int
	}{
		"fresh snapshot is reused":  {time.Minute, 0},
		"stale snapshot is retaken": {2 * time.Hour, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSnapshotHarness(t, []string{"controlPlane"}, controlPlaneNodes(), nil)
			h.plan.Status.EtcdSnapshot = &patchv1alpha1.EtcdSnapshotStatus{
				State: patchv1alpha1.EtcdSnapshotSucceeded, Key: "old", TakenAt: &metav1.Time{Time: time.Now().Add(-tc.age)},
			}
			if err := h.r.Status().Update(context.Background(), h.plan); err != nil {
				t.Fatal(err)
			}

			h.round()
			h.round()
			if h.taker.count() != tc.snapshots {
				t.Fatalf("%d snapshots, want %d", h.taker.count(), tc.snapshots)
			}
			if jobs := listJobNodes(t, h.r); !slices.Equal(jobs, []string{"cp-1"}) {
				t.Fatalf("jobs = %v, want [cp-1]", jobs)
			}
		})
	}
}

func TestEtcdSnapshotIsSkippedWhenEtcdIsExternal(t *testing.T) {
	h := newSnapshotHarness(t, []string{"controlPlane"}, controlPlaneNodes(), func(s *patchv1alpha1.PatchPlanSpec) {
		s.HealthGate = &patchv1alpha1.HealthGateSpec{Etcd: new(bool)}
	})

	h.round()
	if st := h.plan.Status.EtcdSnapshot; st == nil || st.State != patchv1alpha1.EtcdSnapshotSkipped || h.taker.count() != 0 {
		t.Fatalf("status = %+v, %d snapshots, want Skipped", st, h.taker.count())
	}
	h.round()
	if jobs := listJobNodes(t, h.r); !slices.Equal(jobs, []string{"cp-1"}) {
		t.Fatalf("jobs = %v, want [cp-1]", jobs)
	}
}

type probeStore struct {
	snapshotstore.Store
	putErr error
}

func (p *probeStore) Put(context.Context, string, io.Reader) error { return p.putErr }
func (p *probeStore) Delete(context.Context, ...string) error      { return nil }

func TestPreflightChecksTheSnapshotBucket(t *testing.T) {
	for name, tc := range map[string]struct {
		secretRef *patchv1alpha1.SecretReference
		putErr    error
		wantFail  string
	}{
		"writable bucket":   {},
		"missing Secret":    {secretRef: &patchv1alpha1.SecretReference{Name: "nope"}, wantFail: "nope"},
		"unwritable bucket": {putErr: errors.New("AccessDenied"), wantFail: "AccessDenied"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSnapshotHarness(t, []string{"controlPlane"}, controlPlaneNodes(), func(s *patchv1alpha1.PatchPlanSpec) {
				s.EtcdSnapshot.S3.SecretRef = tc.secretRef
			})
			h.r.NewSnapshotStore = func(context.Context, snapshotstore.S3Config) (snapshotstore.Store, error) {
				return &probeStore{putErr: tc.putErr}, nil
			}

			res := &preflightResult{}
			h.r.checkEtcdSnapshot(context.Background(), h.plan, h.rollout, res)
			if tc.wantFail == "" {
				if len(res.failures) != 0 {
					t.Fatalf("failures = %+v", res.failures)
				}
				return
			}
			if len(res.failures) != 1 || res.failures[0].reason != reasonEtcdSnapshotUnavailable || !strings.Contains(res.failures[0].message, tc.wantFail) {
				t.Fatalf("failures = %+v, want one mentioning %q", res.failures, tc.wantFail)
			}
		})
	}
}

func TestPreflightIgnoresTheBucketWhenNoSnapshotIsTaken(t *testing.T) {
	h := newSnapshotHarness(t, []string{"controlPlane"}, controlPlaneNodes(), func(s *patchv1alpha1.PatchPlanSpec) {
		s.HealthGate = &patchv1alpha1.HealthGateSpec{Etcd: new(bool)}
	})
	h.r.NewSnapshotStore = func(context.Context, snapshotstore.S3Config) (snapshotstore.Store, error) {
		return &probeStore{putErr: errors.New("AccessDenied")}, nil
	}

	res := &preflightResult{}
	h.r.checkEtcdSnapshot(context.Background(), h.plan, h.rollout, res)
	if len(res.failures) != 0 {
		t.Fatalf("failures = %+v, want none as healthGate.etcd is false", res.failures)
	}
}

func TestEtcdSnapshotBackoffStaysCapped(t *testing.T) {
	var tracker etcdSnapshotTracker
	run := &snapshotRun{}
	fail := func(context.Context) (patchv1alpha1.EtcdSnapshotStatus, error) {
		return patchv1alpha1.EtcdSnapshotStatus{}, errors.New("boom")
	}
	for range 100 {
		tracker.run(context.Background(), run, time.Minute, fail)
		if wait := time.Until(run.nextTry); wait <= 0 || wait > etcdSnapshotMaxBackoff {
			t.Fatalf("attempt %d: next try in %s, want within (0, %s]", run.attempts, wait, etcdSnapshotMaxBackoff)
		}
	}
}

func TestEtcdSnapshotOutcomeIsKeptUntilForgotten(t *testing.T) {
	var tracker etcdSnapshotTracker
	var mu sync.Mutex
	calls := 0
	take := func(context.Context) (patchv1alpha1.EtcdSnapshotStatus, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return patchv1alpha1.EtcdSnapshotStatus{State: patchv1alpha1.EtcdSnapshotSucceeded, Key: "k"}, nil
	}
	var got *patchv1alpha1.EtcdSnapshotStatus
	for deadline := time.Now().Add(5 * time.Second); got == nil && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		got, _ = tracker.step(context.Background(), "p", time.Hour, take)
	}
	if got == nil {
		t.Fatal("no outcome")
	}

	// The status write failed: the next reconcile must get the same outcome, not start a new upload.
	again, _ := tracker.step(context.Background(), "p", time.Hour, take)
	if again == nil || again.Key != "k" {
		t.Fatalf("outcome = %+v, want the kept one", again)
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("%d snapshots, want 1", n)
	}
	tracker.forget("p")
	if res, _ := tracker.step(context.Background(), "p", time.Hour, take); res != nil {
		t.Fatalf("outcome = %+v after forget, want a fresh run", res)
	}
}

func TestSnapshotStoreCredentials(t *testing.T) {
	secret := func(namespace string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "s3"}, Data: data}
	}
	keys := map[string][]byte{s3AccessKeyID: []byte("id"), s3SecretAccessKey: []byte("topsecret")}
	for name, tc := range map[string]struct {
		secret  *corev1.Secret
		refNS   string
		wantErr string
	}{
		"operator namespace":  {secret: secret(testNamespace, keys)},
		"foreign namespace":   {secret: secret(testNamespace, keys), refNS: "other", wantErr: "operator namespace"},
		"missing Secret":      {wantErr: "failed to read"},
		"missing secret key":  {secret: secret(testNamespace, map[string][]byte{s3AccessKeyID: []byte("id")}), wantErr: s3SecretAccessKey},
		"ambient with no ref": {},
	} {
		t.Run(name, func(t *testing.T) {
			r := testReconciler(t)
			if tc.secret != nil {
				if err := r.Create(context.Background(), tc.secret); err != nil {
					t.Fatal(err)
				}
			}
			var got snapshotstore.S3Config
			r.NewSnapshotStore = func(_ context.Context, cfg snapshotstore.S3Config) (snapshotstore.Store, error) {
				got = cfg
				return &probeStore{}, nil
			}
			spec := &patchv1alpha1.EtcdSnapshotSpec{S3: patchv1alpha1.EtcdSnapshotS3{Bucket: "b", KMSKeyID: "kms"}}
			if name != "ambient with no ref" {
				spec.S3.SecretRef = &patchv1alpha1.SecretReference{Name: "s3", Namespace: tc.refNS}
			}

			_, err := r.snapshotStore(context.Background(), spec)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "topsecret") {
					t.Fatalf("err = %v, want one mentioning %q and no credentials", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantID := "id"
			if spec.S3.SecretRef == nil {
				wantID = ""
			}
			if got.Bucket != "b" || got.KMSKeyID != "kms" || got.AccessKeyID != wantID {
				t.Fatalf("config = %+v", got)
			}
		})
	}
}

func TestEtcdSnapshotWaitsForTheBusyControlPlaneNode(t *testing.T) {
	h := newSnapshotHarness(t, []string{"controlPlane"}, controlPlaneNodes(), nil)
	nodes := controlPlaneNodes()
	busy := &patchv1alpha1.PatchJob{
		ObjectMeta: metav1.ObjectMeta{Name: "other-cp-2"},
		Spec:       patchv1alpha1.PatchJobSpec{NodeName: "cp-2", PatchPlanRef: "other"},
		Status:     patchv1alpha1.PatchJobStatus{Phase: patchv1alpha1.PatchJobPhaseUpgrading},
	}
	for _, obj := range []client.Object{&nodes[0], &nodes[1], busy} {
		if err := h.r.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}

	h.round()
	if h.taker.count() != 0 || h.plan.Status.Phase == patchv1alpha1.PatchPhaseSnapshottingEtcd || len(listJobNodes(t, h.r)) != 1 {
		t.Fatalf("phase %q, %d snapshots, jobs %v: want no snapshot while cp-2 is being patched", h.plan.Status.Phase, h.taker.count(), listJobNodes(t, h.r))
	}
}

func TestEtcdSnapshotRunningStatusIsWrittenOnce(t *testing.T) {
	h := newSnapshotHarness(t, []string{"controlPlane"}, controlPlaneNodes(), nil)
	h.taker.err = errors.New("AccessDenied")

	h.round()
	h.round() // reports the error of the first attempt
	if err := h.r.Get(context.Background(), client.ObjectKeyFromObject(h.plan), h.plan); err != nil {
		t.Fatal(err)
	}
	version := h.plan.ResourceVersion
	h.round() // the retry is not due yet, so nothing changed
	if err := h.r.Get(context.Background(), client.ObjectKeyFromObject(h.plan), h.plan); err != nil {
		t.Fatal(err)
	}
	if h.plan.ResourceVersion != version {
		t.Fatalf("resourceVersion %s -> %s, want no write while phase and message are unchanged", version, h.plan.ResourceVersion)
	}
}
