package controllers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/nodeutil"
	"github.com/uozalp/kangal-patch/internal/patchutil"
	"github.com/uozalp/kangal-patch/internal/scheduling"
	"github.com/uozalp/kangal-patch/internal/talos"
)

const (
	prePullStallTimeout = 90 * time.Second
	prePullMinBackoff   = time.Minute
	prePullMaxBackoff   = 5 * time.Minute
	requeueForPrePull   = 10 * time.Second
)

// imagePuller pulls the plan's installer image onto node. It returns the image and, when nothing
// was pulled on purpose, why the node was skipped.
type imagePuller func(ctx context.Context, plan *patchv1alpha1.PatchPlan, node *corev1.Node) (image, skipped string, err error)

// prePull is the in-memory state of one node's pull. Only finished pulls are kept in status; a
// restart simply starts the unfinished ones again.
type prePull struct {
	start, nextTry time.Time
	attempts       int
	running        bool
	lastErr        string
	result         *patchv1alpha1.PrePulledNode
}

// prePullTracker runs pulls in the background so a slow registry never blocks a reconcile.
type prePullTracker struct {
	mu    sync.Mutex
	pulls map[string]*prePull // key: plan name + "/" + node UID
}

// forget drops the state of a deleted plan.
func (t *prePullTracker) forget(plan string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k := range t.pulls {
		if strings.HasPrefix(k, plan+"/") {
			delete(t.pulls, k)
		}
	}
}

// gateOnPrePull pulls the installer image onto the nodes about to be patched (every pending node of
// the rollout, or only those of group in perGroup mode) and returns how long to wait, or zero once
// each has a result in status.prePulledNodes. A failing pull is retried with backoff and is only
// given up, as Failed, after prePull.timeout.
func (r *PatchPlanReconciler) gateOnPrePull(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout, group *scheduling.Group, jobsByNode map[string]*patchv1alpha1.PatchJob) (time.Duration, error) {
	enabled, mode, concurrency, timeout := patchPlan.PrePull()
	if !enabled {
		return 0, nil
	}

	groups := rollout.Groups
	if mode == patchv1alpha1.PrePullPerGroup {
		groups = []scheduling.Group{*group}
	}
	done := map[string]bool{}
	for _, p := range patchPlan.Status.PrePulledNodes {
		done[p.Node+"/"+p.UID] = true
	}
	var todo []*corev1.Node
	total := 0
	for i := range groups {
		if patchPlan.ProvisionerFor(groups[i].Name) != "" {
			continue // replaced, not upgraded
		}
		for j := range groups[i].Nodes {
			node := &groups[i].Nodes[j]
			if _, scheduled := jobsByNode[node.Name]; scheduled {
				continue
			}
			total++
			if !done[node.Name+"/"+string(node.UID)] {
				todo = append(todo, node)
			}
		}
	}

	if len(todo) == 0 {
		if patchPlan.Status.Phase != patchv1alpha1.PatchPhasePrePulling {
			return 0, nil
		}
		r.event(patchPlan, corev1.EventTypeNormal, "PrePullCompleted", "installer image pre-pulled")
		return 0, r.markInProgress(ctx, patchPlan)
	}

	plan := patchPlan.DeepCopy() // the background pulls must not share the object this reconcile mutates
	results, errs := r.prePulls.step(ctx, patchPlan.Name, todo, concurrency, timeout, func(ctx context.Context, node *corev1.Node) (string, string, error) {
		return r.pullImage(ctx, plan, node)
	})
	for _, res := range results {
		switch res.Result {
		case patchv1alpha1.PrePullFailed:
			r.event(patchPlan, corev1.EventTypeWarning, "PrePullFailed", "node %s: %s", res.Node, res.Message)
		case patchv1alpha1.PrePullSkipped:
			r.event(patchPlan, corev1.EventTypeNormal, "PrePullSkipped", "node %s: %s", res.Node, res.Message)
		}
	}
	if patchPlan.Status.Phase != patchv1alpha1.PatchPhasePrePulling {
		r.event(patchPlan, corev1.EventTypeNormal, "PrePullStarted", "pre-pulling the installer image onto %d node(s)", len(todo))
	}

	message := fmt.Sprintf("PrePulling: installer image on %d/%d node(s)", total-len(todo)+len(results), total)
	if len(errs) > 0 {
		message += "; retrying: " + truncatedList(errs, preflightMaxNamesInMessages)
	}
	log.FromContext(ctx).Info("pre-pulling installer image", "remaining", len(todo)-len(results), "errors", errs)
	return requeueForPrePull, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		for _, res := range results {
			s.PrePulledNodes = setPrePulled(s.PrePulledNodes, res)
		}
		s.Phase = patchv1alpha1.PatchPhasePrePulling
		s.Message = message
	})
}

// step advances the pulls of nodes: it collects finished ones, gives up those failing longer than
// timeout and starts due ones while fewer than concurrency run. It returns the finished results and
// the last error of every node waiting for a retry.
func (t *prePullTracker) step(ctx context.Context, plan string, nodes []*corev1.Node, concurrency int, timeout time.Duration, pull func(context.Context, *corev1.Node) (string, string, error)) ([]patchv1alpha1.PrePulledNode, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pulls == nil {
		t.pulls = map[string]*prePull{}
	}

	now := time.Now()
	running := 0
	for k, p := range t.pulls {
		if p.running && strings.HasPrefix(k, plan+"/") {
			running++
		}
	}

	var results []patchv1alpha1.PrePulledNode
	var errs []string
	for _, node := range nodes {
		key := plan + "/" + string(node.UID)
		p := t.pulls[key]
		if p == nil {
			p = &prePull{start: now}
			t.pulls[key] = p
		}
		switch {
		case p.result != nil:
			results = append(results, *p.result)
			delete(t.pulls, key)
		case p.running:
		case p.attempts > 0 && now.Sub(p.start) >= timeout:
			results = append(results, patchv1alpha1.PrePulledNode{
				Node: node.Name, UID: string(node.UID), Result: patchv1alpha1.PrePullFailed,
				Message: fmt.Sprintf("gave up after %s: %s", timeout, p.lastErr),
			})
			delete(t.pulls, key)
		case now.Before(p.nextTry) || running >= concurrency:
			if p.lastErr != "" {
				errs = append(errs, node.Name+": "+p.lastErr)
			}
		default:
			p.running = true
			running++
			go t.run(ctx, p, node.DeepCopy(), max(timeout-now.Sub(p.start), prePullStallTimeout), pull)
		}
	}
	return results, errs
}

// run makes one pull attempt and records its outcome in p.
func (t *prePullTracker) run(ctx context.Context, p *prePull, node *corev1.Node, timeout time.Duration, pull func(context.Context, *corev1.Node) (string, string, error)) {
	// Detached from the reconcile, which returns long before the pull ends.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	image, skipped, err := pull(pctx, node)

	t.mu.Lock()
	defer t.mu.Unlock()
	p.running = false
	p.attempts++
	if err != nil {
		p.lastErr = err.Error()
		p.nextTry = time.Now().Add(min(prePullMinBackoff<<(p.attempts-1), prePullMaxBackoff))
		log.FromContext(ctx).Info("pre-pull attempt failed", "node", node.Name, "attempt", p.attempts, "error", p.lastErr)
		return
	}
	res := patchv1alpha1.PrePulledNode{Node: node.Name, UID: string(node.UID), Image: image, Result: patchv1alpha1.PrePullPulled}
	if skipped != "" {
		res.Result, res.Message = patchv1alpha1.PrePullSkipped, skipped
	}
	p.result = &res
}

// setPrePulled replaces the entry of the same node, which may be from a recreated node, or appends.
func setPrePulled(list []patchv1alpha1.PrePulledNode, res patchv1alpha1.PrePulledNode) []patchv1alpha1.PrePulledNode {
	for i := range list {
		if list[i].Node == res.Node {
			list[i] = res
			return list
		}
	}
	return append(list, res)
}

// prePullFailures is the number of nodes whose pre-pull was given up; failurePolicy counts them.
func prePullFailures(status *patchv1alpha1.PatchPlanStatus) int {
	n := 0
	for _, p := range status.PrePulledNodes {
		if p.Result == patchv1alpha1.PrePullFailed {
			n++
		}
	}
	return n
}

func (r *PatchPlanReconciler) pullImage(ctx context.Context, plan *patchv1alpha1.PatchPlan, node *corev1.Node) (string, string, error) {
	if r.PullImage != nil {
		return r.PullImage(ctx, plan, node)
	}
	return pullInstallerImage(ctx, r.Client, r.Namespace, plan, node)
}

// pullInstallerImage resolves the node's installer image exactly as the upgrade does and pulls it.
// Nodes already at the target and nodes whose Talos has no image API are skipped.
func pullInstallerImage(ctx context.Context, reader client.Reader, namespace string, plan *patchv1alpha1.PatchPlan, node *corev1.Node) (string, string, error) {
	talosClient, closeTalos, err := openTalos(ctx, reader, namespace, plan)
	if err != nil {
		return "", "", err
	}
	defer closeTalos()

	addr, err := nodeutil.GetNodeInternalIP(node)
	if err != nil {
		return "", "", err
	}
	target := plan.Spec.Target
	version, err := talosClient.GetVersion(ctx, addr)
	if err != nil {
		return "", "", err
	}
	schematicID := ""
	if target.UsesFactory() {
		if schematicID, err = talosClient.GetSchematicID(ctx, addr); err != nil {
			return "", "", err
		}
	}
	if !needsTalosUpgrade(target, version, schematicID) {
		return "", "already at target version", nil
	}
	if target, err = withNodeInstaller(ctx, talosClient, addr, target); err != nil {
		return "", "", err
	}
	image, err := patchutil.BuildInstallerImage(target, schematicID)
	if err != nil {
		return "", "", err
	}

	if err := talosClient.PullImage(ctx, addr, image, prePullStallTimeout); err != nil {
		if errors.Is(err, talos.ErrImageAPIUnsupported) {
			return image, fmt.Sprintf("Talos %s: %v", version, err), nil
		}
		return image, "", err
	}
	return image, "", nil
}
