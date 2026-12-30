package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	utilversion "k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/nodeutil"
	"github.com/uozalp/kangal-patch/internal/patchutil"
	"github.com/uozalp/kangal-patch/internal/registry"
	"github.com/uozalp/kangal-patch/internal/release"
	"github.com/uozalp/kangal-patch/internal/scheduling"
	"github.com/uozalp/kangal-patch/internal/supportmatrix"
	"github.com/uozalp/kangal-patch/internal/talos"
)

// Reasons set on the PreflightPassed condition.
const (
	reasonPreflightPassed            = "PreflightPassed"
	reasonNoNodesSelected            = "NoNodesSelected"
	reasonPlanConflict               = "PlanConflict"
	reasonKubernetesAPIUnhealthy     = "KubernetesAPIUnhealthy"
	reasonTalosCredentialsInvalid    = "TalosCredentialsInvalid"
	reasonTalosPermissionDenied      = "TalosPermissionDenied"
	reasonNodeUnreachable            = "NodeUnreachable"
	reasonInvalidTarget              = "InvalidTarget"
	reasonTalosImageUnavailable      = "TalosImageUnavailable"
	reasonKubernetesImageUnavailable = "KubernetesImageUnavailable"
	reasonUnsupportedVersionCombo    = "UnsupportedVersionCombination"
	reasonControlPlaneOrder          = "ControlPlaneOrderRequired"
	reasonControlPlaneQuorum         = "ControlPlaneQuorumRisk"
	reasonKubeletNewerThanAPIServer  = "KubeletNewerThanAPIServer"
	reasonDowngrade                  = "DowngradeNotSupported"
	reasonVersionJump                = "VersionJumpTooLarge"
	reasonInvalidLabelValue          = "InvalidLabelValue"
	reasonInvalidHookNamespace       = "InvalidHookNamespace"
	reasonReservedHookEnv            = "ReservedHookEnv"
	reasonEtcdSnapshotUnavailable    = "EtcdSnapshotUnavailable"
)

const (
	requeueWhenPreflightFailed    = time.Minute // re-run so fixing the cause (e.g. a Secret) self-heals
	preflightCallTimeout          = 15 * time.Second
	preflightImageCheckTimeout    = 2 * time.Minute // factory.talos.dev builds an image on its first request
	preflightNodeProbeConcurrency = 10
	preflightMaxNamesInMessages   = 20
)

type preflightFailure struct {
	reason  string
	message string
}

type preflightResult struct {
	failures []preflightFailure
	passed   []string
	// schematicID is the schematic the image of provisioner groups is built from.
	schematicID string
}

func (p *preflightResult) fail(reason, format string, args ...any) {
	p.failures = append(p.failures, preflightFailure{reason: reason, message: fmt.Sprintf(format, args...)})
}

func (p *preflightResult) pass(format string, args ...any) {
	p.passed = append(p.passed, fmt.Sprintf(format, args...))
}

// nodeProbe is what the Talos API and the Kubernetes Node reported for a single node.
type nodeProbe struct {
	node              string
	controlPlane      bool
	version           string
	kubernetesVersion string
	schematicID       string
	// target is the plan's target with this node's installer and secure boot filled in.
	target patchv1alpha1.TargetSpec
}

// ensurePreflight runs the pre-flight checks once, before the first PatchJob of the plan is created,
// and reports whether scheduling may proceed. The result is recorded in the PreflightPassed condition;
// a failed run sets the plan to Failed and the caller retries until it passes.
func (r *PatchPlanReconciler) ensurePreflight(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout, jobsByNode map[string]*patchv1alpha1.PatchJob) (bool, error) {
	// Once rollout has started nodes are expected to be cordoned/rebooting, so re-checking would be misleading.
	if len(jobsByNode) > 0 {
		return true, nil
	}

	cond := meta.FindStatusCondition(patchPlan.Status.Conditions, patchv1alpha1.ConditionPreflightPassed)
	if cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration == patchPlan.Generation {
		return true, nil
	}

	logger := log.FromContext(ctx)

	if patchPlan.Status.Phase == "" || patchPlan.Status.Phase == patchv1alpha1.PatchPhasePending {
		if err := r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
			s.Phase = patchv1alpha1.PatchPhasePreflighting
			s.Message = "Running preflight checks"
		}); err != nil {
			return false, err
		}
	}

	res, err := r.runPreflight(ctx, patchPlan, rollout)
	if err != nil {
		return false, err
	}

	result := metav1.Condition{
		Type:               patchv1alpha1.ConditionPreflightPassed,
		Status:             metav1.ConditionTrue,
		Reason:             reasonPreflightPassed,
		Message:            strings.Join(res.passed, "; "),
		ObservedGeneration: patchPlan.Generation,
	}
	phase, message := patchv1alpha1.PatchPhasePending, "Preflight passed: "+result.Message
	passed := len(res.failures) == 0

	if !passed {
		messages := make([]string, len(res.failures))
		for i, f := range res.failures {
			messages[i] = f.message
		}
		result.Status, result.Reason, result.Message = metav1.ConditionFalse, res.failures[0].reason, strings.Join(messages, "; ")
		phase, message = patchv1alpha1.PatchPhaseFailed, "Preflight failed: "+result.Message
		logger.Info("preflight failed", "failures", messages, "passed", res.passed)
	} else {
		logger.Info("preflight passed", "checks", res.passed)
	}

	return passed, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		meta.SetStatusCondition(&s.Conditions, result)
		s.Phase, s.Message = phase, message
		if passed && s.NodeCutoffTime == nil {
			s.NodeCutoffTime = newestCreation(rollout.Nodes())
		}
		// Once an image is being published its schematic is fixed
		if passed && res.schematicID != "" && (s.Image == nil || len(s.Image.Images) == 0) {
			s.Image = &patchv1alpha1.ImageStatus{SchematicID: res.schematicID}
		}
	})
}

func newestCreation(nodes []corev1.Node) *metav1.Time {
	newest := metav1.Time{}
	for i := range nodes {
		if newest.Before(&nodes[i].CreationTimestamp) {
			newest = nodes[i].CreationTimestamp
		}
	}
	return &newest
}

// runPreflight executes every check and returns the passed and failed results. A non-nil error means
// a check couldn't be evaluated for a transient reason and should be retried rather than reported as a plan failure.
func (r *PatchPlanReconciler) runPreflight(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout) (*preflightResult, error) {
	res := &preflightResult{}

	targetNodes := rollout.Nodes()
	if len(targetNodes) == 0 {
		if rollout.Selected == 0 {
			res.fail(reasonNoNodesSelected, "nodeSelector %s matched no nodes", metav1.FormatLabelSelector(patchPlan.Spec.NodeSelector))
		} else {
			res.fail(reasonNoNodesSelected, "none of the %d selected node(s) matches a group in strategy.order [%s]",
				rollout.Selected, strings.Join(scheduling.Order(patchPlan.Spec), ", "))
		}
		return res, nil
	}

	names := make([]string, len(targetNodes))
	for i := range targetNodes {
		names[i] = targetNodes[i].Name
	}
	res.pass("%d node(s) selected: %s", len(names), truncatedList(names, preflightMaxNamesInMessages))
	res.pass("rollout plan: %s", describeRollout(rollout))
	if len(rollout.Unassigned) > 0 {
		res.pass("%d selected node(s) match no group in strategy.order and are left untouched: %s",
			len(rollout.Unassigned), truncatedList(rollout.Unassigned, preflightMaxNamesInMessages))
	}

	checkHealthCheckExpressions(&patchPlan.Spec, res)
	r.checkHooks(&patchPlan.Spec, res)
	checkLabelValues(patchPlan.Name, names, res)
	r.checkEtcdSnapshot(ctx, patchPlan, rollout, res)
	checkUpgradeOrder(patchPlan.Spec.Target, rollout, res)
	r.checkAPIServerSkew(patchPlan.Spec.Target, rollout, res)
	if err := rollout.CheckControlPlaneQuorum(); err != nil {
		res.fail(reasonControlPlaneQuorum, "%v", err)
	}
	if err := r.warnTwoControlPlaneNodes(ctx, rollout, res); err != nil {
		return nil, err
	}

	if err := r.checkConflictingPlans(ctx, patchPlan, targetNodes, res); err != nil {
		return nil, err
	}

	r.checkKubernetesAPI(ctx, res)

	probes := r.checkTalosNodes(ctx, patchPlan, targetNodes, res)
	res.schematicID = r.checkProvisioners(ctx, patchPlan, rollout, probes, res)

	checkNoDowngrade(patchPlan.Spec.Target, probes, res)
	checkVersionJumps(patchPlan.Spec.Target, probes, res)
	checkTalosImages(ctx, patchPlan.Spec.Target, probes, res)
	checkKubernetesImages(ctx, patchPlan.Spec.Target, res)
	checkVersionCompatibility(ctx, patchPlan.Spec.Target, probes, res)

	return res, nil
}

// warnTwoControlPlaneNodes notes in the passed checks that a cluster with exactly two control plane
// nodes loses etcd quorum while one of them reboots. It does not block the plan.
func (r *PatchPlanReconciler) warnTwoControlPlaneNodes(ctx context.Context, rollout *scheduling.Rollout, res *preflightResult) error {
	if len(rollout.ControlPlaneNodes()) == 0 {
		return nil
	}
	controlPlane, err := nodeutil.ListControlPlaneNodes(ctx, r.Client)
	if err != nil {
		return err
	}
	if len(controlPlane) == 2 {
		res.pass("WARNING: the cluster has exactly 2 control plane nodes; etcd loses quorum and the Kubernetes API is unavailable while one of them reboots")
	}
	return nil
}

// describeRollout summarizes the node count and concurrency of every group in schedule order.
func describeRollout(rollout *scheduling.Rollout) string {
	parts := make([]string, len(rollout.Groups))
	for i, g := range rollout.Groups {
		parts[i] = fmt.Sprintf("%s: %d node(s), concurrency %d", g.Name, len(g.Nodes), g.Concurrency)
	}
	return strings.Join(parts, "; ")
}

// checkLabelValues rejects a plan or node name that can't be a label value: both are set as labels on
// PatchJobs, Leases and hook Jobs, so creating them would fail on every reconcile.
func checkLabelValues(planName string, nodeNames []string, res *preflightResult) {
	for _, name := range append([]string{planName}, nodeNames...) {
		if msgs := validation.IsValidLabelValue(name); len(msgs) > 0 {
			res.fail(reasonInvalidLabelValue, "name %q is not usable as a label value: %s", name, strings.Join(msgs, "; "))
		}
	}
}

// checkUpgradeOrder rejects a strategy.order that can't carry the requested upgrade. A Kubernetes
// upgrade needs every control plane node upgraded before any worker; the configured order is never
// silently changed.
func checkUpgradeOrder(target patchv1alpha1.TargetSpec, rollout *scheduling.Rollout, res *preflightResult) {
	if target.KubernetesVersion == "" {
		return
	}
	if err := rollout.CheckControlPlaneFirst(); err != nil {
		res.fail(reasonControlPlaneOrder,
			"the requested Kubernetes upgrade requires control plane nodes to be upgraded before worker nodes, but %v; no PatchJobs have been created", err)
		return
	}
	res.pass("strategy.order upgrades control plane nodes before worker nodes")
}

// checkAPIServerSkew covers a Kubernetes upgrade whose rollout has no control plane node: nothing in the
// plan upgrades the API server first, so the running one must already be at least the target minor.
func (r *PatchPlanReconciler) checkAPIServerSkew(target patchv1alpha1.TargetSpec, rollout *scheduling.Rollout, res *preflightResult) {
	if target.KubernetesVersion == "" || r.Discovery == nil || len(rollout.ControlPlaneNodes()) > 0 {
		return
	}
	info, err := r.Discovery.ServerVersion()
	if err != nil {
		res.fail(reasonKubernetesAPIUnhealthy, "unable to read the Kubernetes API server version: %v", err)
		return
	}
	checkKubeletSkew(target.KubernetesVersion, info.GitVersion, res)
}

// checkKubeletSkew fails when the target kubelet minor version is newer than the API server's.
func checkKubeletSkew(targetVersion, apiServerVersion string, res *preflightResult) {
	target, err := utilversion.ParseGeneric(targetVersion)
	if err != nil {
		res.fail(reasonInvalidTarget, "invalid kubernetesVersion %q: %v", targetVersion, err)
		return
	}
	server, err := utilversion.ParseGeneric(apiServerVersion)
	if err != nil {
		res.fail(reasonKubernetesAPIUnhealthy, "unparsable API server version %q: %v", apiServerVersion, err)
		return
	}
	if target.Major() > server.Major() || (target.Major() == server.Major() && target.Minor() > server.Minor()) {
		res.fail(reasonKubeletNewerThanAPIServer,
			"target Kubernetes %s is newer than the running API server %s and no control plane node is in the rollout to upgrade it first",
			targetVersion, apiServerVersion)
		return
	}
	res.pass("target Kubernetes %s does not outrun the API server %s", targetVersion, apiServerVersion)
}

// blocksPlan reports whether other is running, or is about to run and wins the tie against plan.
// Plans not started yet are ordered by creationTimestamp then name so exactly one of two
// simultaneously applied plans proceeds.
func blocksPlan(other, plan *patchv1alpha1.PatchPlan) bool {
	switch other.Status.Phase {
	case patchv1alpha1.PatchPhasePrePulling, patchv1alpha1.PatchPhasePreHooks, patchv1alpha1.PatchPhaseSnapshottingEtcd, patchv1alpha1.PatchPhaseInProgress, patchv1alpha1.PatchPhasePaused:
		return true
	case "", patchv1alpha1.PatchPhasePending, patchv1alpha1.PatchPhasePreflighting:
		if !other.CreationTimestamp.Equal(&plan.CreationTimestamp) {
			return other.CreationTimestamp.Before(&plan.CreationTimestamp)
		}
		return other.Name < plan.Name
	}
	return false
}

func (r *PatchPlanReconciler) hasUnfinishedJobs(ctx context.Context, planName string) (bool, error) {
	jobs, err := r.listPatchJobs(ctx, planName)
	if err != nil {
		return false, fmt.Errorf("failed to list PatchJobs of %s: %w", planName, err)
	}
	return slices.ContainsFunc(jobs, func(j patchv1alpha1.PatchJob) bool { return !j.Status.Phase.IsTerminal() }), nil
}

// checkConflictingPlans fails if another active PatchPlan targets any of the same nodes.
func (r *PatchPlanReconciler) checkConflictingPlans(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, targetNodes []corev1.Node, res *preflightResult) error {
	var plans patchv1alpha1.PatchPlanList
	if err := r.List(ctx, &plans); err != nil {
		return fmt.Errorf("failed to list PatchPlans: %w", err)
	}

	mine := make(map[string]struct{}, len(targetNodes))
	for i := range targetNodes {
		mine[targetNodes[i].Name] = struct{}{}
	}

	conflicts := 0
	for i := range plans.Items {
		other := &plans.Items[i]
		if other.Name == patchPlan.Name || !other.DeletionTimestamp.IsZero() || other.IsAutoUpdateTemplate() {
			continue
		}
		if !blocksPlan(other, patchPlan) {
			// A failed or cancelled plan stops scheduling, but its PatchJobs keep patching their nodes
			busy, err := r.hasUnfinishedJobs(ctx, other.Name)
			if err != nil {
				return err
			}
			if !busy {
				continue
			}
		}

		nodes, err := nodeutil.ListMatchingNodes(ctx, r.Client, other.Spec.NodeSelector)
		if err != nil {
			return err
		}
		otherRollout, err := scheduling.Resolve(nodes, other.Spec)
		if err != nil {
			// An invalid plan fails its own preflight and schedules nothing
			continue
		}

		var overlap []string
		for _, n := range otherRollout.Nodes() {
			if _, ok := mine[n.Name]; ok {
				overlap = append(overlap, n.Name)
			}
		}
		if len(overlap) > 0 {
			res.fail(reasonPlanConflict, "PatchPlan %s is %s and targets the same node(s): %s",
				other.Name, other.Status.Phase, truncatedList(overlap, preflightMaxNamesInMessages))
			conflicts++
		}
	}

	if conflicts == 0 {
		res.pass("no other active PatchPlan targets the same nodes")
	}
	return nil
}

// checkKubernetesAPI verifies the API server reports ready.
func (r *PatchPlanReconciler) checkKubernetesAPI(ctx context.Context, res *preflightResult) {
	if r.Discovery == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, preflightCallTimeout)
	defer cancel()

	if _, err := r.Discovery.RESTClient().Get().AbsPath("/readyz").DoRaw(ctx); err != nil {
		res.fail(reasonKubernetesAPIUnhealthy, "Kubernetes API /readyz check failed: %v", err)
		return
	}
	res.pass("Kubernetes API /readyz is healthy")
}

// checkTalosNodes verifies the Talos credentials work and every selected node answers on the Talos
// API. It returns what each reachable node reported, or nil if the Talos API can't be used at all.
func (r *PatchPlanReconciler) checkTalosNodes(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, targetNodes []corev1.Node, res *preflightResult) []nodeProbe {
	talosClient, closeTalos, err := openTalos(ctx, r.Client, r.Namespace, patchPlan)
	if err != nil {
		res.fail(reasonTalosCredentialsInvalid, "%v", err)
		return nil
	}
	defer closeTalos()

	connCtx, cancel := context.WithTimeout(ctx, preflightCallTimeout)
	defer cancel()
	if err := talosClient.CheckConnection(connCtx); err != nil {
		failTalos(res, reasonTalosCredentialsInvalid, err)
		return nil
	}
	res.pass("Talos credentials accepted")
	r.warnTalosCredentials(ctx, patchPlan, res)
	if !checkTalosRole(ctx, talosClient, &targetNodes[0], res) {
		return nil
	}

	target := patchPlan.Spec.Target
	type outcome struct {
		probe nodeProbe
		err   error
	}
	outcomes := make([]outcome, len(targetNodes))
	sem := make(chan struct{}, preflightNodeProbeConcurrency)
	var wg sync.WaitGroup
	for i := range targetNodes {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()

			probe, err := probeNode(ctx, talosClient, &targetNodes[i], target)
			outcomes[i] = outcome{probe: probe, err: err}
		})
	}
	wg.Wait()

	var probes []nodeProbe
	unreachable := 0
	for i, o := range outcomes {
		if o.err != nil {
			if talos.PermissionDenied(o.err) {
				failTalos(res, reasonNodeUnreachable, o.err)
			} else {
				res.fail(reasonNodeUnreachable, "node %s is not reachable via the Talos API: %v", targetNodes[i].Name, o.err)
			}
			unreachable++
			continue
		}
		probes = append(probes, o.probe)
	}
	if unreachable == 0 {
		res.pass("all %d node(s) reachable via the Talos API", len(probes))
	}
	return probes
}

// checkTalosRole fails preflight when the credentials lack os:admin, which every plan needs to upgrade
// Talos or patch Kubernetes components. It reports whether the plan may continue.
func checkTalosRole(ctx context.Context, talosClient *talos.Client, node *corev1.Node, res *preflightResult) bool {
	addr, err := nodeutil.GetNodeInternalIP(node)
	if err != nil {
		return true // reported per node by probeNode
	}
	ctx, cancel := context.WithTimeout(ctx, preflightCallTimeout)
	defer cancel()
	if err := talosClient.CheckAdminRole(ctx, addr); err != nil {
		failTalos(res, reasonTalosCredentialsInvalid, err)
		return false
	}
	res.pass("Talos credentials have the os:admin role")
	return true
}

// failTalos records err, using a dedicated reason and message when the credentials' role is insufficient.
func failTalos(res *preflightResult, reason string, err error) {
	if talos.PermissionDenied(err) {
		res.fail(reasonTalosPermissionDenied, "the Talos credentials' role is not allowed to call the Talos API (%v); upgrading Talos and patching Kubernetes components require os:admin", err)
		return
	}
	res.fail(reason, "%v", err)
}

// warnTalosCredentials notes, without blocking the plan, a client certificate that is about to
// expire and a single endpoint that makes a reboot of that node break the run.
func (r *PatchPlanReconciler) warnTalosCredentials(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, res *preflightResult) {
	cfg, err := resolveTalosConfig(ctx, r.Client, r.Namespace, patchPlan)
	if err != nil {
		return
	}
	// The in-cluster talosconfig points at the talos.default Service, which spans every control plane node.
	if len(cfg.Endpoints) == 1 && !cfg.AutoRenewed {
		res.pass("WARNING: only one Talos endpoint is configured; list several control plane endpoints so rebooting one does not break the run")
	}
	days := patchPlan.Spec.TalosConfig.CertExpiryWarningDays
	if days == 0 || cfg.AutoRenewed {
		return
	}
	expiry, err := cfg.ClientCertExpiry()
	if err != nil {
		return
	}
	if left := time.Until(expiry); left < time.Duration(days)*24*time.Hour {
		res.pass("WARNING: the Talos client certificate expires %s (within %d days)", expiry.UTC().Format(time.RFC3339), days)
	}
}

func probeNode(ctx context.Context, talosClient *talos.Client, node *corev1.Node, target patchv1alpha1.TargetSpec) (nodeProbe, error) {
	addr, err := nodeutil.GetNodeInternalIP(node)
	if err != nil {
		return nodeProbe{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, preflightCallTimeout)
	defer cancel()

	probe := nodeProbe{node: node.Name, controlPlane: nodeutil.IsControlPlane(node), kubernetesVersion: node.Status.NodeInfo.KubeletVersion}
	if probe.version, err = talosClient.GetVersion(ctx, addr); err != nil {
		return nodeProbe{}, err
	}
	if target.TalosVersion != "" && target.UsesFactory() {
		if probe.schematicID, err = talosClient.GetSchematicID(ctx, addr); err != nil {
			return nodeProbe{}, err
		}
		if probe.target, err = withNodeInstaller(ctx, talosClient, addr, target); err != nil {
			return nodeProbe{}, err
		}
	} else {
		probe.target = target
	}
	return probe, nil
}

// isDowngrade reports whether target is an older version than current; unparsable versions are not.
func isDowngrade(current, target string) bool {
	c, err := release.ParseVersion(current)
	if err != nil {
		return false
	}
	t, err := release.ParseVersion(target)
	return err == nil && t.Compare(c) < 0
}

// checkNoDowngrade rejects a Kubernetes target older than any node's kubelet (etcd data may already be
// migrated, so never allowed) and a Talos target older than a node's version unless allowTalosDowngrade is set.
func checkNoDowngrade(target patchv1alpha1.TargetSpec, probes []nodeProbe, res *preflightResult) {
	var talosOlder, k8sOlder []string
	for _, p := range probes {
		if target.TalosVersion != "" && isDowngrade(p.version, target.TalosVersion) {
			talosOlder = append(talosOlder, fmt.Sprintf("%s (%s)", p.node, p.version))
		}
		if target.KubernetesVersion != "" && isDowngrade(p.kubernetesVersion, target.KubernetesVersion) {
			k8sOlder = append(k8sOlder, fmt.Sprintf("%s (%s)", p.node, p.kubernetesVersion))
		}
	}
	if len(talosOlder) > 0 {
		list := truncatedList(talosOlder, preflightMaxNamesInMessages)
		if target.AllowTalosDowngrade {
			res.pass("Talos downgrade to %s explicitly allowed for: %s", target.TalosVersion, list)
		} else {
			res.fail(reasonDowngrade, "target Talos %s is older than the running version on: %s; set target.allowTalosDowngrade: true to roll back",
				target.TalosVersion, list)
		}
	}
	if len(k8sOlder) > 0 {
		res.fail(reasonDowngrade, "target Kubernetes %s is older than the running version on: %s; Kubernetes downgrades are never allowed",
			target.KubernetesVersion, truncatedList(k8sOlder, preflightMaxNamesInMessages))
	}
}

const (
	maxControlPlaneMinorJump = 1 // kube-apiserver must not skip a minor version
	maxKubeletMinorSkew      = 3 // kubelet may trail kube-apiserver by up to three minors
)

// minorsAhead returns how many minor versions target is ahead of current; unparsable versions give 0.
// shortcut: the major version is ignored, fine for Kubernetes 1.x and Talos 1.x.
func minorsAhead(current, target string) int {
	c, err := release.ParseVersion(current)
	if err != nil {
		return 0
	}
	t, err := release.ParseVersion(target)
	if err != nil {
		return 0
	}
	return int(t.Minor()) - int(c.Minor())
}

// checkVersionJumps fails a Kubernetes target that skips a minor on a control plane node or leaves a worker's
// kubelet more than three minors behind (https://kubernetes.io/releases/version-skew-policy/), and warns when
// Talos would skip a minor, since Talos only tests upgrades between adjacent minors.
func checkVersionJumps(target patchv1alpha1.TargetSpec, probes []nodeProbe, res *preflightResult) {
	var talosJump, controlPlaneJump, workerJump []string
	for _, p := range probes {
		if target.TalosVersion != "" && minorsAhead(p.version, target.TalosVersion) > 1 {
			talosJump = append(talosJump, fmt.Sprintf("%s (%s)", p.node, p.version))
		}
		if target.KubernetesVersion == "" {
			continue
		}
		jump := minorsAhead(p.kubernetesVersion, target.KubernetesVersion)
		switch {
		case p.controlPlane && jump > maxControlPlaneMinorJump:
			controlPlaneJump = append(controlPlaneJump, fmt.Sprintf("%s (%s)", p.node, p.kubernetesVersion))
		case !p.controlPlane && jump > maxKubeletMinorSkew:
			workerJump = append(workerJump, fmt.Sprintf("%s (%s)", p.node, p.kubernetesVersion))
		}
	}
	if len(talosJump) > 0 {
		res.pass("WARNING: target Talos %s is more than one minor ahead of: %s; Talos only tests adjacent minors and a skipped upgrade can silently boot the old partition, upgrade in stages",
			target.TalosVersion, truncatedList(talosJump, preflightMaxNamesInMessages))
	}
	if len(controlPlaneJump) > 0 {
		res.fail(reasonVersionJump, "target Kubernetes %s is more than one minor ahead of control plane node(s): %s; the API server cannot skip minor versions, upgrade one minor at a time",
			target.KubernetesVersion, truncatedList(controlPlaneJump, preflightMaxNamesInMessages))
	}
	if len(workerJump) > 0 {
		res.fail(reasonVersionJump, "target Kubernetes %s is more than three minors ahead of worker node(s): %s; a kubelet may trail the API server by at most three minors",
			target.KubernetesVersion, truncatedList(workerJump, preflightMaxNamesInMessages))
	}
}

// checkTalosImages verifies the installer image exists for every node that still needs the Talos upgrade.
func checkTalosImages(ctx context.Context, target patchv1alpha1.TargetSpec, probes []nodeProbe, res *preflightResult) {
	if target.TalosVersion == "" {
		return
	}

	images := map[string][]string{}
	invalid := false
	for _, p := range probes {
		if !needsTalosUpgrade(target, p.version, p.schematicID) {
			continue
		}
		image, err := patchutil.BuildInstallerImage(p.target, p.schematicID)
		if err != nil {
			res.fail(reasonInvalidTarget, "node %s: %v", p.node, err)
			invalid = true
			continue
		}
		images[image] = append(images[image], p.node)
	}

	imageNames := make([]string, 0, len(images))
	for image := range images {
		imageNames = append(imageNames, image)
	}
	slices.Sort(imageNames)

	if len(imageNames) == 0 {
		if !invalid {
			res.pass("no node needs the Talos upgrade to %s", target.TalosVersion)
		}
		return
	}

	checker := registry.Checker{HTTPClient: &http.Client{Timeout: preflightImageCheckTimeout}}
	for _, image := range imageNames {
		err := checker.Exists(ctx, image)
		switch {
		case err == nil:
			res.pass("installer image %s exists", image)
		case errors.Is(err, registry.ErrNotFound):
			res.fail(reasonTalosImageUnavailable, "installer image %s does not exist (needed by %s)",
				image, truncatedList(images[image], preflightMaxNamesInMessages))
		default:
			res.fail(reasonTalosImageUnavailable, "unable to verify installer image %s: %v", image, err)
		}
	}
}

// checkKubernetesImages verifies the kubelet and control plane images exist before any node is patched
// to pull them.
func checkKubernetesImages(ctx context.Context, target patchv1alpha1.TargetSpec, res *preflightResult) {
	v := target.KubernetesVersion
	if v == "" {
		return
	}

	checker := registry.Checker{HTTPClient: &http.Client{Timeout: preflightImageCheckTimeout}}
	for _, image := range []string{
		patchutil.BuildKubeletImage(v),
		patchutil.BuildAPIServerImage(v),
		patchutil.BuildControllerManagerImage(v),
		patchutil.BuildSchedulerImage(v),
	} {
		err := checker.Exists(ctx, image)
		switch {
		case err == nil:
			res.pass("Kubernetes image %s exists", image)
		case errors.Is(err, registry.ErrNotFound):
			res.fail(reasonKubernetesImageUnavailable, "Kubernetes image %s does not exist", image)
		default:
			res.fail(reasonKubernetesImageUnavailable, "unable to verify Kubernetes image %s: %v", image, err)
		}
	}
}

// versionPair is a Talos and Kubernetes version running together on a node.
type versionPair struct{ talos, kubernetes string }

func (v versionPair) String() string {
	return fmt.Sprintf("Talos %s + Kubernetes %s", v.talos, v.kubernetes)
}

// checkVersionCompatibility treats the support matrix as a matrix, per distinct combination of
// versions found on the nodes: the current combination is reported, and the combination each node
// ends up with once the plan is done must be supported. A Talos-only upgrade is therefore also
// checked against the kubelet version the node keeps running.
func checkVersionCompatibility(ctx context.Context, target patchv1alpha1.TargetSpec, probes []nodeProbe, res *preflightResult) {
	type transition struct{ current, desired versionPair }

	seen := map[transition]struct{}{}
	var transitions []transition
	for _, p := range probes {
		current := versionPair{talos: p.version, kubernetes: p.kubernetesVersion}
		desired := versionPair{
			talos:      firstNonEmpty(target.TalosVersion, p.version),
			kubernetes: firstNonEmpty(target.KubernetesVersion, p.kubernetesVersion),
		}
		t := transition{current, desired}
		if _, ok := seen[t]; ok || desired.kubernetes == "" || desired.talos == "" {
			continue
		}
		seen[t] = struct{}{}
		transitions = append(transitions, t)
	}
	slices.SortFunc(transitions, func(a, b transition) int {
		return strings.Compare(a.current.String()+a.desired.String(), b.current.String()+b.desired.String())
	})

	logger := log.FromContext(ctx)
	for _, t := range transitions {
		if t.current.kubernetes != "" {
			if err := supportmatrix.ValidateKubernetesVersion(t.current.talos, t.current.kubernetes); err != nil && !errors.Is(err, supportmatrix.ErrUnknownTalosVersion) {
				res.pass("current combination %s is outside the support matrix (%v)", t.current, err)
			}
		}
		if t.current == t.desired {
			continue
		}

		err := supportmatrix.ValidateKubernetesVersion(t.desired.talos, t.desired.kubernetes)
		switch {
		case err == nil:
			res.pass("target combination %s is supported (from %s)", t.desired, t.current)
		case errors.Is(err, supportmatrix.ErrUnknownTalosVersion):
			res.pass("target combination %s not verified (Talos version missing from the matrix)", t.desired)
			logger.Info("skipping version compatibility check, Talos version missing from the matrix", "talosVersion", t.desired.talos)
		default:
			res.fail(reasonUnsupportedVersionCombo, "target combination %s is invalid (from %s): %v", t.desired, t.current, err)
		}
	}
}

// truncatedList joins up to limit items, noting how many were omitted.
func truncatedList(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:limit], ", "), len(items)-limit)
}
