package controllers

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/nodeutil"
	"github.com/uozalp/kangal-patch/internal/scheduling"
	"github.com/uozalp/kangal-patch/internal/snapshotstore"
)

const (
	etcdSnapshotMinBackoff = 30 * time.Second
	etcdSnapshotMaxBackoff = 2 * time.Minute
	etcdSnapshotMinAttempt = time.Minute
	requeueForEtcdSnapshot = 10 * time.Second
)

// Keys of the Secret spec.etcdSnapshot.s3.secretRef points to.
const (
	s3AccessKeyID     = "AWS_ACCESS_KEY_ID"
	s3SecretAccessKey = "AWS_SECRET_ACCESS_KEY"
)

// snapshotTaker takes an etcd snapshot from source and uploads it. A returned error is retried.
type snapshotTaker func(ctx context.Context, plan *patchv1alpha1.PatchPlan, source *corev1.Node) (patchv1alpha1.EtcdSnapshotStatus, error)

// snapshotRun is the in-memory state of one plan's snapshot. Only the outcome is kept in status;
// a restart simply starts the unfinished attempt again.
type snapshotRun struct {
	start, nextTry time.Time
	attempts       int
	running        bool
	lastErr        string
	result         *patchv1alpha1.EtcdSnapshotStatus
}

// etcdSnapshotTracker runs snapshots in the background so a large upload never blocks a reconcile.
type etcdSnapshotTracker struct {
	mu   sync.Mutex
	runs map[string]*snapshotRun // key: plan name
}

// forget drops the state of a plan, once its outcome is recorded or the plan is deleted. The outcome
// stays in the tracker until then, so a failed status write does not cost a second snapshot.
func (t *etcdSnapshotTracker) forget(plan string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.runs, plan)
}

// step advances the snapshot of plan: it returns the outcome once there is one, either the
// snapshot or, after timeout of failing attempts, a Failed result, until the caller forgets the plan. Until then it starts a new
// attempt when due and returns the last error, if any.
func (t *etcdSnapshotTracker) step(ctx context.Context, plan string, timeout time.Duration, take func(context.Context) (patchv1alpha1.EtcdSnapshotStatus, error)) (*patchv1alpha1.EtcdSnapshotStatus, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.runs == nil {
		t.runs = map[string]*snapshotRun{}
	}
	now := time.Now()
	run := t.runs[plan]
	if run == nil {
		run = &snapshotRun{start: now}
		t.runs[plan] = run
	}
	switch {
	case run.result != nil:
		return run.result, ""
	case run.running:
	case run.attempts > 0 && now.Sub(run.start) >= timeout:
		run.result = &patchv1alpha1.EtcdSnapshotStatus{
			State:   patchv1alpha1.EtcdSnapshotFailed,
			Message: fmt.Sprintf("gave up after %s: %s", timeout, run.lastErr),
		}
		return run.result, ""
	case now.Before(run.nextTry):
	default:
		run.running = true
		go t.run(ctx, run, max(timeout-now.Sub(run.start), etcdSnapshotMinAttempt), take)
	}
	return nil, run.lastErr
}

// run makes one snapshot attempt and records its outcome in run.
func (t *etcdSnapshotTracker) run(ctx context.Context, run *snapshotRun, timeout time.Duration, take func(context.Context) (patchv1alpha1.EtcdSnapshotStatus, error)) {
	// Detached from the reconcile, which returns long before the upload ends.
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	res, err := take(actx)

	t.mu.Lock()
	defer t.mu.Unlock()
	run.running = false
	run.attempts++
	if err != nil {
		run.lastErr = err.Error()
		run.nextTry = time.Now().Add(min(etcdSnapshotMinBackoff<<min(run.attempts-1, 6), etcdSnapshotMaxBackoff))
		log.FromContext(ctx).Info("etcd snapshot attempt failed", "attempt", run.attempts, "error", run.lastErr)
		return
	}
	run.result = &res
}

// etcdSnapshotFailures is the number of times a snapshot was given up; failurePolicy counts them.
func etcdSnapshotFailures(status *patchv1alpha1.PatchPlanStatus) int {
	return status.EtcdSnapshotFailures
}

// gateOnEtcdSnapshot makes sure a snapshot younger than etcdSnapshot.staleAfter exists before a
// control plane node of group is scheduled, and returns how long to wait, or zero once it does.
// A snapshot that keeps failing for etcdSnapshot.timeout counts as one failure towards
// failurePolicy.maxFailures; no control plane node is scheduled until one succeeds.
func (r *PatchPlanReconciler) gateOnEtcdSnapshot(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, group *scheduling.Group, pending []*corev1.Node) (time.Duration, error) {
	spec, timeout, staleAfter := patchPlan.EtcdSnapshot()
	if spec == nil || patchPlan.ProvisionerFor(group.Name) != "" {
		return 0, nil
	}
	next := firstControlPlane(pending)
	if next == nil {
		return 0, nil
	}

	if etcd, _ := patchPlan.HealthGateFor(group.Name); !etcd {
		if st := patchPlan.Status.EtcdSnapshot; st != nil && st.State == patchv1alpha1.EtcdSnapshotSkipped {
			return 0, nil
		}
		r.event(patchPlan, corev1.EventTypeNormal, "EtcdSnapshotSkipped", "healthGate.etcd is false, etcd is not managed by Talos")
		return 0, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
			s.EtcdSnapshot = &patchv1alpha1.EtcdSnapshotStatus{State: patchv1alpha1.EtcdSnapshotSkipped, Message: "healthGate.etcd is false, etcd is not managed by Talos"}
		})
	}

	if st := patchPlan.Status.EtcdSnapshot; st != nil && st.State == patchv1alpha1.EtcdSnapshotSucceeded && st.TakenAt != nil && time.Since(st.TakenAt.Time) < staleAfter {
		return 0, nil
	}

	// Another control plane node is being patched: the scheduler holds this one back anyway, and a
	// snapshot is taken once that node has finished.
	if busy, err := r.controlPlaneBusy(ctx, next); err != nil || busy != "" {
		return 0, err
	}

	source, err := r.snapshotSource(ctx, next)
	if err != nil {
		return 0, err
	}
	plan := patchPlan.DeepCopy() // the background attempt must not share the object this reconcile mutates
	res, lastErr := r.etcdSnapshots.step(ctx, patchPlan.Name, timeout, func(ctx context.Context) (patchv1alpha1.EtcdSnapshotStatus, error) {
		return r.takeSnapshot(ctx, plan, source)
	})
	if res == nil {
		return requeueForEtcdSnapshot, r.reportSnapshotRunning(ctx, patchPlan, source, lastErr)
	}
	wait, err := r.recordSnapshot(ctx, patchPlan, res)
	if err == nil {
		r.etcdSnapshots.forget(patchPlan.Name)
	}
	return wait, err
}

func (r *PatchPlanReconciler) reportSnapshotRunning(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, source *corev1.Node, lastErr string) error {
	message := "SnapshottingEtcd: snapshot of etcd on " + source.Name
	if lastErr != "" {
		message += "; retrying: " + lastErr
	}
	if patchPlan.Status.Phase == patchv1alpha1.PatchPhaseSnapshottingEtcd && patchPlan.Status.Message == message {
		return nil
	}
	if patchPlan.Status.Phase != patchv1alpha1.PatchPhaseSnapshottingEtcd {
		r.event(patchPlan, corev1.EventTypeNormal, "EtcdSnapshotStarted", "taking an etcd snapshot from node %s", source.Name)
	}
	log.FromContext(ctx).Info("taking etcd snapshot", "node", source.Name, "error", lastErr)
	return r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		s.Phase = patchv1alpha1.PatchPhaseSnapshottingEtcd
		s.Message = message
	})
}

// recordSnapshot stores the outcome of a snapshot. A failure keeps the fields of the last good
// snapshot, which is still in the bucket, and blocks scheduling by returning a wait.
func (r *PatchPlanReconciler) recordSnapshot(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, res *patchv1alpha1.EtcdSnapshotStatus) (time.Duration, error) {
	if res.State == patchv1alpha1.EtcdSnapshotFailed {
		r.event(patchPlan, corev1.EventTypeWarning, "EtcdSnapshotFailed", "%s", res.Message)
		return requeueImmediate, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
			failed := &patchv1alpha1.EtcdSnapshotStatus{}
			if s.EtcdSnapshot != nil {
				failed = s.EtcdSnapshot.DeepCopy()
			}
			failed.State, failed.Message = patchv1alpha1.EtcdSnapshotFailed, res.Message
			s.EtcdSnapshot = failed
			s.EtcdSnapshotFailures++
			s.Message = "etcd snapshot failed: " + res.Message
		})
	}

	r.event(patchPlan, corev1.EventTypeNormal, "EtcdSnapshotCompleted", "etcd snapshot of node %s stored as s3://%s/%s (%d bytes, sha256 %s)",
		res.Node, res.Bucket, res.Key, res.Size, res.SHA256)
	if res.Message != "" {
		r.event(patchPlan, corev1.EventTypeWarning, "EtcdSnapshotRetentionFailed", "%s", res.Message)
	}
	return 0, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		s.EtcdSnapshot = res
		s.Message = "etcd snapshot stored"
	})
}

// firstControlPlane returns the first control plane node of nodes, or nil.
func firstControlPlane(nodes []*corev1.Node) *corev1.Node {
	for _, n := range nodes {
		if nodeutil.IsControlPlane(n) {
			return n
		}
	}
	return nil
}

// snapshotSource picks the control plane node to snapshot: a Ready one other than next, which is
// about to be taken down, or next itself when there is none.
func (r *PatchPlanReconciler) snapshotSource(ctx context.Context, next *corev1.Node) (*corev1.Node, error) {
	controlPlane, err := nodeutil.ListControlPlaneNodes(ctx, r.Client)
	if err != nil {
		return nil, err
	}
	for i := range controlPlane {
		if controlPlane[i].Name != next.Name && nodeutil.IsReady(&controlPlane[i]) {
			return &controlPlane[i], nil
		}
	}
	return next, nil
}

// takeSnapshot streams the snapshot of source's etcd member straight to the bucket, then prunes
// old snapshots. A pruning failure is reported in the result, never as an error.
func (r *PatchPlanReconciler) takeSnapshot(ctx context.Context, plan *patchv1alpha1.PatchPlan, source *corev1.Node) (patchv1alpha1.EtcdSnapshotStatus, error) {
	if r.TakeEtcdSnapshot != nil {
		return r.TakeEtcdSnapshot(ctx, plan, source)
	}
	spec, _, _ := plan.EtcdSnapshot()
	store, err := r.snapshotStore(ctx, spec)
	if err != nil {
		return patchv1alpha1.EtcdSnapshotStatus{}, err
	}
	talosClient, closeTalos, err := openTalos(ctx, r.Client, r.Namespace, plan)
	if err != nil {
		return patchv1alpha1.EtcdSnapshotStatus{}, err
	}
	defer closeTalos()
	addr, err := nodeutil.GetNodeInternalIP(source)
	if err != nil {
		return patchv1alpha1.EtcdSnapshotStatus{}, err
	}
	version, err := talosClient.GetVersion(ctx, addr)
	if err != nil {
		return patchv1alpha1.EtcdSnapshotStatus{}, err
	}
	stream, err := talosClient.EtcdSnapshot(ctx, addr)
	if err != nil {
		return patchv1alpha1.EtcdSnapshotStatus{}, err
	}
	defer func() { _ = stream.Close() }()

	now := time.Now().UTC()
	key := snapshotstore.Key(spec.S3.Prefix, spec.ClusterName, plan.Name, now.Format(time.RFC3339), version)
	up, err := snapshotstore.Upload(ctx, store, key, stream)
	if err != nil {
		return patchv1alpha1.EtcdSnapshotStatus{}, err
	}
	res := patchv1alpha1.EtcdSnapshotStatus{
		State: patchv1alpha1.EtcdSnapshotSucceeded, Bucket: spec.S3.Bucket, Key: key, Size: up.Size, SHA256: up.SHA256,
		// Stamped when the upload ends: a slow upload must not make the snapshot stale on arrival.
		TakenAt: &metav1.Time{Time: time.Now().UTC()}, Node: source.Name,
	}
	if err := snapshotstore.Prune(ctx, store, snapshotstore.Folder(spec.S3.Prefix, spec.ClusterName, plan.Name), spec.Retain); err != nil {
		res.Message = "retention failed, old snapshots were kept: " + err.Error()
	}
	return res, nil
}

// snapshotStore opens the bucket of spec with the credentials of its Secret, which must live in the
// operator namespace, or the ambient credentials when there is none. Credentials never appear in errors.
func (r *PatchPlanReconciler) snapshotStore(ctx context.Context, spec *patchv1alpha1.EtcdSnapshotSpec) (snapshotstore.Store, error) {
	s3 := spec.S3
	cfg := snapshotstore.S3Config{
		Bucket: s3.Bucket, Region: s3.Region, Endpoint: s3.Endpoint, ForcePathStyle: s3.ForcePathStyle, KMSKeyID: s3.KMSKeyID,
	}
	if ref := s3.SecretRef; ref != nil {
		if ref.Namespace != "" && ref.Namespace != r.Namespace {
			return nil, fmt.Errorf("etcdSnapshot.s3.secretRef.namespace must be the operator namespace %q", r.Namespace)
		}
		var secret corev1.Secret
		if err := r.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: ref.Name}, &secret); err != nil {
			return nil, fmt.Errorf("failed to read etcdSnapshot Secret %s: %w", ref.Name, err)
		}
		cfg.AccessKeyID, cfg.SecretAccessKey = string(secret.Data[s3AccessKeyID]), string(secret.Data[s3SecretAccessKey])
		if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
			return nil, fmt.Errorf("etcdSnapshot Secret %s must hold %s and %s", ref.Name, s3AccessKeyID, s3SecretAccessKey)
		}
	}
	if r.NewSnapshotStore != nil {
		return r.NewSnapshotStore(ctx, cfg)
	}
	return snapshotstore.NewS3(ctx, cfg)
}

// snapshotsAreTaken reports whether the gate will take a snapshot for some control plane node of
// the rollout. It mirrors the skips of gateOnEtcdSnapshot: provisioner groups and healthGate.etcd false.
func snapshotsAreTaken(patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout) bool {
	for i := range rollout.Groups {
		g := &rollout.Groups[i]
		if etcd, _ := patchPlan.HealthGateFor(g.Name); !etcd || patchPlan.ProvisionerFor(g.Name) != "" {
			continue
		}
		for j := range g.Nodes {
			if nodeutil.IsControlPlane(&g.Nodes[j]) {
				return true
			}
		}
	}
	return false
}

// checkEtcdSnapshot proves before any node is touched that snapshots can be written to the bucket.
func (r *PatchPlanReconciler) checkEtcdSnapshot(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout, res *preflightResult) {
	spec, _, _ := patchPlan.EtcdSnapshot()
	if spec == nil {
		return
	}
	if !snapshotsAreTaken(patchPlan, rollout) {
		res.pass("etcd snapshot is enabled but no control plane node would be snapshotted (none in the rollout, or etcd is not managed by Talos), none is taken")
		return
	}
	store, err := r.snapshotStore(ctx, spec)
	if err != nil {
		res.fail(reasonEtcdSnapshotUnavailable, "%v", err)
		return
	}
	pctx, cancel := context.WithTimeout(ctx, preflightCallTimeout)
	defer cancel()
	folder := snapshotstore.Folder(spec.S3.Prefix, spec.ClusterName, patchPlan.Name)
	if err := snapshotstore.Probe(pctx, store, folder); err != nil {
		res.fail(reasonEtcdSnapshotUnavailable, "etcd snapshot bucket %s: %v", spec.S3.Bucket, strings.TrimSpace(err.Error()))
		return
	}
	res.pass("etcd snapshots can be written to s3://%s/%s", spec.S3.Bucket, strings.TrimPrefix(folder, "/"))
}
