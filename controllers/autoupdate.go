package controllers

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/nodeutil"
	"github.com/uozalp/kangal-patch/internal/release"
	"github.com/uozalp/kangal-patch/internal/scheduling"
	"github.com/uozalp/kangal-patch/internal/slack"
)

const (
	minAutoUpdateCheckInterval = time.Minute
	requeueAutoUpdateRetry     = 5 * time.Minute // retry sooner than checkInterval when a check fails
	autoUpdateCheckTimeout     = 2 * time.Minute

	waitingMessagePrefix = "Waiting for PatchPlan"
)

// releaseLister provides the stable Talos releases an auto-update chooses from.
type releaseLister interface {
	List(ctx context.Context) ([]release.Release, error)
}

// reconcileAutoUpdate handles an auto-update template: it watches for releases and publishes the
// completed ones. A failed publish only schedules a retry; it never holds back the release check.
func (r *PatchPlanReconciler) reconcileAutoUpdate(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan) (ctrl.Result, error) {
	result, err := r.watchReleases(ctx, patchPlan)
	if err != nil {
		return result, err
	}
	retryAfter, err := r.publishPromotions(ctx, patchPlan)
	if retryAfter > 0 && (result.RequeueAfter == 0 || result.RequeueAfter > retryAfter) {
		result.RequeueAfter = retryAfter
	}
	return result, err
}

// watchReleases never patches nodes: when a newer release qualifies and no earlier child plan is
// still unfinished, it creates a child PatchPlan with target.talosVersion set, which then runs
// through the normal flow.
func (r *PatchPlanReconciler) watchReleases(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	spec := patchPlan.Spec.Target.AutoUpdate

	interval := max(spec.CheckInterval.Duration, minAutoUpdateCheckInterval)

	if patchPlan.Spec.Cancelled {
		var syncErr error
		if spec.SlackApprovalEnabled() && r.Slack != nil {
			if syncErr = r.cancelApproval(ctx, patchPlan); syncErr == nil {
				_, syncErr = r.syncApproval(ctx, patchPlan, false)
			}
		}
		if err := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseCancelled, "Auto-update cancelled by user", nil); err != nil {
			return ctrl.Result{}, err
		}
		if syncErr != nil {
			logger.Info("Slack approval sync failed", "error", syncErr.Error())
			return ctrl.Result{RequeueAfter: requeueSlackRetry}, nil
		}
		return ctrl.Result{}, nil
	}
	if patchPlan.Spec.Paused {
		err := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhasePaused, "Auto-update paused by user", nil)
		return ctrl.Result{RequeueAfter: requeueWhenPaused}, err
	}

	if patchPlan.Status.Phase != patchv1alpha1.PatchPhaseWatching {
		if err := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, "Watching for new Talos releases", nil); err != nil {
			return ctrl.Result{}, err
		}
	}

	if spec.SlackApprovalEnabled() {
		if msg := r.slackUnavailable(); msg != "" {
			logger.Info("auto-update is waiting on Slack approval, which cannot run", "reason", msg)
			err := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, msg, nil)
			return ctrl.Result{RequeueAfter: interval}, err
		}
		// A decision must not wait for the check interval, so this runs before the interval gate.
		created, syncErr := r.syncApproval(ctx, patchPlan, true)
		if created != "" {
			message := fmt.Sprintf("Created approved PatchPlan %s", created)
			if err := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, message, func(s *patchv1alpha1.AutoUpdateStatus) { s.LastCreatedPlan = created }); err != nil {
				return ctrl.Result{}, err
			}
		}
		if syncErr != nil {
			logger.Info("Slack approval sync failed", "error", syncErr.Error())
			err := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, "Slack approval sync failed: "+syncErr.Error(), nil)
			return ctrl.Result{RequeueAfter: requeueSlackRetry}, err
		}
	}

	var children patchv1alpha1.PatchPlanList
	if err := r.List(ctx, &children, client.MatchingLabels{patchv1alpha1.LabelParentPlan: patchPlan.Name}); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list child PatchPlans: %w", err)
	}
	for i := range children.Items {
		child := &children.Items[i]
		if child.Status.Phase == patchv1alpha1.PatchPhaseCompleted {
			continue
		}
		message := fmt.Sprintf("%s %s (%s) to complete before creating another", waitingMessagePrefix, child.Name, phaseOrPending(child.Status.Phase))
		err := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, message, nil)
		return ctrl.Result{RequeueAfter: interval}, err
	}

	if last := patchPlan.Status.AutoUpdate; last != nil && last.LastCheckTime != nil {
		if wait := interval - time.Since(last.LastCheckTime.Time); wait > 0 {
			var err error
			if strings.HasPrefix(patchPlan.Status.Message, waitingMessagePrefix) {
				next := last.LastCheckTime.Add(interval).UTC().Format(time.RFC3339)
				err = r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, "Next release check at "+next, nil)
			}
			return ctrl.Result{RequeueAfter: wait}, err
		}
	}

	checkCtx, cancel := context.WithTimeout(ctx, autoUpdateCheckTimeout)
	defer cancel()
	promotionProblems := r.checkPromotionAccess(checkCtx, patchPlan)
	if len(promotionProblems) > 0 && !slices.Equal(promotionProblems, promotionStateOf(patchPlan).Problems) {
		r.promotionEvent(patchPlan, corev1.EventTypeWarning, "PromotionCheckFailed", "%s", strings.Join(promotionProblems, "; "))
	}
	nodes, versions, err := r.talosVersions(checkCtx, patchPlan)
	if err == nil {
		// Lagging nodes are caught up before a newer release is selected, as the lowest version drives that choice.
		var catchUpMessage, catchUpPlan string
		catchUpMessage, catchUpPlan, err = r.catchUp(checkCtx, patchPlan, children.Items, nodes, versions)
		if err == nil && catchUpMessage != "" {
			err = r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, catchUpMessage, func(s *patchv1alpha1.AutoUpdateStatus) {
				s.LastCheckTime = &metav1.Time{Time: time.Now()}
				if catchUpPlan != "" {
					s.LastCreatedPlan = catchUpPlan
				}
			})
			return ctrl.Result{RequeueAfter: interval}, err
		}
	}
	var current release.Version
	var result release.Result
	var overrideIgnored string
	if err == nil {
		current, result, overrideIgnored, err = r.checkForRelease(checkCtx, patchPlan, spec, versions)
	}
	if err != nil {
		logger.Info("auto-update release check failed", "error", err.Error())
		statusErr := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, "Release check failed: "+err.Error(), nil)
		return ctrl.Result{RequeueAfter: min(interval, requeueAutoUpdateRetry)}, statusErr
	}

	// A release whose child plan already exists must not be announced again; nothing can be approved.
	childName := ""
	if result.Target != nil {
		childName = childPlanName(patchPlan, result.Target.Version.String())
	}
	childExists := slices.ContainsFunc(children.Items, func(c patchv1alpha1.PatchPlan) bool { return c.Name == childName })
	if spec.SlackApprovalEnabled() {
		announce := result.Target
		if childExists {
			announce = nil
		}
		if err := r.announceRelease(ctx, patchPlan, announce, current, result.Evidence); err != nil {
			logger.Info("Slack announcement failed", "error", err.Error())
			statusErr := r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, "Slack announcement failed: "+err.Error(), nil)
			return ctrl.Result{RequeueAfter: requeueSlackRetry}, statusErr
		}
	}

	message := "Up to date"
	var createdPlan string
	switch {
	case result.Target != nil && spec.SlackApprovalEnabled() && childExists:
		message = fmt.Sprintf("PatchPlan %s already exists but nodes still run Talos %s", childName, current)
	case result.Target != nil && spec.SlackApprovalEnabled():
		message = fmt.Sprintf("Talos %s awaits approval in Slack", result.Target.Version)
	case result.Target != nil:
		version := result.Target.Version.String()
		name, created, err := r.createChildPlan(ctx, patchPlan, version, nil)
		if err != nil {
			return ctrl.Result{}, err
		}
		if created {
			createdPlan = name
			message = fmt.Sprintf("Created PatchPlan %s for Talos %s", name, version)
			logger.Info("created child PatchPlan for new Talos release", "plan", name, "from", current, "to", version)
		} else {
			message = fmt.Sprintf("PatchPlan %s already exists but nodes still run Talos %s", name, current)
		}
	case result.Pending != nil:
		eligibleAt := result.Pending.PublishedAt.Add(spec.MinReleaseAge.Duration)
		message = fmt.Sprintf("Talos %s is newer than %s but not eligible until %s (minReleaseAge %s)",
			result.Pending.Version, current, eligibleAt.UTC().Format(time.RFC3339), spec.MinReleaseAge.Duration)
	case len(result.Held) > 0:
		message = strings.Join(heldBackLines(result.Held), "; ")
	}
	heldBack := heldBackLines(result.Held)

	err = r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, message, func(s *patchv1alpha1.AutoUpdateStatus) {
		s.LastCheckTime = &metav1.Time{Time: time.Now()}
		s.CurrentVersion = current.String()
		s.LatestVersion = versionString(result.Latest)
		s.PendingVersion = versionString(result.Pending)
		setGateStatus(s, heldBack, overrideIgnored, promotionProblems)
		if createdPlan != "" {
			s.LastCreatedPlan = createdPlan
		}
	})
	return ctrl.Result{RequeueAfter: interval}, err
}

// checkForRelease determines the lowest of the nodes' Talos versions and which release, if any,
// should replace it. A non-empty overrideIgnored explains an override annotation that was not applied.
func (r *PatchPlanReconciler) checkForRelease(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, spec *patchv1alpha1.AutoUpdateSpec, versions map[string]release.Version) (current release.Version, result release.Result, overrideIgnored string, err error) {
	first := true
	for _, v := range versions {
		if first || v.Compare(current) < 0 {
			current, first = v, false
		}
	}

	releases, err := r.Releases.List(ctx)
	if err != nil {
		return release.Version{}, release.Result{}, "", err
	}

	var exclude map[string]bool
	if spec.SlackApprovalEnabled() && patchPlan.Status.AutoUpdate != nil {
		exclude = slack.Excluded(patchPlan.Status.AutoUpdate.Approval)
	}
	now := time.Now()
	override, overrideIgnored := validOverride(patchPlan.Annotations[patchv1alpha1.AnnotationPromotionOverride], releases, current, spec.Allow)
	gate := r.promotionGate(ctx, patchPlan, override, now)
	return current, release.Select(releases, current, spec.Allow, spec.MinReleaseAge.Duration, now, exclude, gate), overrideIgnored, nil
}

// setGateStatus records the promotion gate outcome, creating the status only when there is something to report.
func setGateStatus(s *patchv1alpha1.AutoUpdateStatus, heldBack []string, overrideIgnored string, problems []string) {
	if s.Promotion == nil && len(heldBack) == 0 && overrideIgnored == "" && len(problems) == 0 {
		return
	}
	p := promotionStatus(s)
	p.HeldBack, p.OverrideIgnored, p.Problems = heldBack, overrideIgnored, problems
}

// promotionStateOf returns the recorded promotion status of plan, or the zero value without one.
func promotionStateOf(plan *patchv1alpha1.PatchPlan) patchv1alpha1.PromotionStatus {
	if st := plan.Status.AutoUpdate; st != nil && st.Promotion != nil {
		return *st.Promotion
	}
	return patchv1alpha1.PromotionStatus{}
}

// talosVersions returns the nodes the template selects and the version the Talos API reports for each.
func (r *PatchPlanReconciler) talosVersions(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan) ([]corev1.Node, map[string]release.Version, error) {
	nodes, err := nodeutil.ListMatchingNodes(ctx, r.Client, patchPlan.Spec.NodeSelector)
	if err != nil {
		return nil, nil, err
	}
	rollout, err := scheduling.Resolve(nodes, patchPlan.Spec)
	if err != nil {
		return nil, nil, err
	}
	targetNodes := rollout.Nodes()
	if len(targetNodes) == 0 {
		return nil, nil, fmt.Errorf("nodeSelector and strategy.order matched no nodes")
	}

	talosClient, closeTalos, err := openTalos(ctx, r.Client, r.Namespace, patchPlan)
	if err != nil {
		return nil, nil, err
	}
	defer closeTalos()

	versions := make(map[string]release.Version, len(targetNodes))
	for i := range targetNodes {
		probe, err := probeNode(ctx, talosClient, &targetNodes[i], patchv1alpha1.TargetSpec{})
		if err != nil {
			return nil, nil, fmt.Errorf("node %s is not reachable via the Talos API: %w", targetNodes[i].Name, err)
		}
		if versions[targetNodes[i].Name], err = release.ParseVersion(probe.version); err != nil {
			return nil, nil, fmt.Errorf("node %s: %w", targetNodes[i].Name, err)
		}
	}
	return targetNodes, versions, nil
}

// catchUp creates a child that brings the nodes running a Talos version below the newest child's up
// to that version. It returns a message whenever a node lags, in which case no newer release may be
// selected: a node whose job in a child for that version failed is left for the user to retry.
func (r *PatchPlanReconciler) catchUp(ctx context.Context, parent *patchv1alpha1.PatchPlan, children []patchv1alpha1.PatchPlan, nodes []corev1.Node, versions map[string]release.Version) (message, created string, err error) {
	var newest *patchv1alpha1.PatchPlan
	var target release.Version
	for i := range children {
		v, err := release.ParseVersion(children[i].Spec.Target.TalosVersion)
		if err == nil && (newest == nil || v.Compare(target) > 0) {
			newest, target = &children[i], v
		}
	}
	if newest == nil {
		return "", "", nil
	}
	version := newest.Spec.Target.TalosVersion

	taken := map[string]bool{}
	failedIn := map[string]string{}
	var annotations map[string]string
	for i := range children {
		c := &children[i]
		taken[c.Name] = true
		if c.Spec.Target.TalosVersion != version {
			continue
		}
		if thread := c.Annotations[patchv1alpha1.AnnotationSlackThread]; thread != "" {
			annotations = map[string]string{
				patchv1alpha1.AnnotationSlackChannel: c.Annotations[patchv1alpha1.AnnotationSlackChannel],
				patchv1alpha1.AnnotationSlackThread:  thread,
			}
		}
		jobs, err := r.listPatchJobs(ctx, c.Name)
		if err != nil {
			return "", "", fmt.Errorf("failed to list PatchJobs of %s: %w", c.Name, err)
		}
		for j := range jobs {
			if jobs[j].Status.Phase == patchv1alpha1.PatchJobPhaseFailed {
				failedIn[jobs[j].Spec.NodeName] = c.Name
			}
		}
	}

	var hostnames, notes []string
	for i := range nodes {
		n := &nodes[i]
		v := versions[n.Name]
		if v.Compare(target) >= 0 {
			continue
		}
		hostname := n.Labels[corev1.LabelHostname]
		switch {
		case failedIn[n.Name] != "":
			notes = append(notes, fmt.Sprintf("Node %s still runs Talos %s; its PatchJob in %s failed, delete the failed job to retry it", n.Name, v, failedIn[n.Name]))
		case hostname == "":
			notes = append(notes, fmt.Sprintf("Node %s still runs Talos %s but has no %s label to catch it up", n.Name, v, corev1.LabelHostname))
		default:
			hostnames = append(hostnames, hostname)
		}
	}
	if len(hostnames) > 0 {
		slices.Sort(hostnames)
		if created, err = r.createCatchUpPlan(ctx, parent, version, hostnames, annotations, taken); err != nil {
			return "", "", err
		}
		notes = append([]string{fmt.Sprintf("Created catch-up PatchPlan %s for Talos %s on %s", created, version, strings.Join(hostnames, ", "))}, notes...)
		log.FromContext(ctx).Info("created catch-up PatchPlan for lagging nodes", "plan", created, "version", version, "nodes", hostnames)
	}
	return strings.Join(notes, "; "), created, nil
}

// createCatchUpPlan creates the child that rolls out version to the given hostnames only. It keeps the
// template's selector, so a node that left the pool meanwhile is not patched.
func (r *PatchPlanReconciler) createCatchUpPlan(ctx context.Context, parent *patchv1alpha1.PatchPlan, version string, hostnames []string, annotations map[string]string, taken map[string]bool) (string, error) {
	name := ""
	for n := 1; name == "" || taken[name]; n++ {
		name = fmt.Sprintf("%s-%d", childPlanName(parent, version), n)
	}
	child := newChildPlan(parent, name, version)
	child.Annotations = annotations
	selector := parent.Spec.NodeSelector.DeepCopy()
	if selector == nil {
		selector = &metav1.LabelSelector{}
	}
	selector.MatchExpressions = append(selector.MatchExpressions, metav1.LabelSelectorRequirement{
		Key: corev1.LabelHostname, Operator: metav1.LabelSelectorOpIn, Values: hostnames,
	})
	child.Spec.NodeSelector = selector

	if err := r.Create(ctx, child); err != nil {
		return "", fmt.Errorf("failed to create PatchPlan %s: %w", name, err)
	}
	return name, nil
}

func childPlanName(parent *patchv1alpha1.PatchPlan, version string) string {
	return fmt.Sprintf("%s-%s", parent.Name, version)
}

// newChildPlan builds a child of the template that rolls out version. The child deliberately has no
// owner reference, so deleting the template leaves its plans and their PatchJobs in place.
func newChildPlan(parent *patchv1alpha1.PatchPlan, name, version string) *patchv1alpha1.PatchPlan {
	child := &patchv1alpha1.PatchPlan{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{patchv1alpha1.LabelParentPlan: parent.Name},
		},
		Spec: *parent.Spec.DeepCopy(),
	}
	child.Spec.Target.AutoUpdate = nil
	child.Spec.Target.TalosVersion = version
	child.Spec.Paused = false
	child.Spec.Cancelled = false
	return child
}

// createChildPlan creates the PatchPlan that rolls out version. It reports false if the plan already
// exists. A non-nil approvalMessage is the Slack release message, in whose thread the plan reports
// its progress.
func (r *PatchPlanReconciler) createChildPlan(ctx context.Context, parent *patchv1alpha1.PatchPlan, version string, approvalMessage *patchv1alpha1.SlackMessageRef) (string, bool, error) {
	child := newChildPlan(parent, childPlanName(parent, version), version)
	if approvalMessage != nil && approvalMessage.MessageTS != "" {
		child.Annotations = map[string]string{
			patchv1alpha1.AnnotationSlackChannel: approvalMessage.ChannelID,
			patchv1alpha1.AnnotationSlackThread:  approvalMessage.MessageTS,
		}
	}

	overridden := overrideNames(parent, version)
	if overridden {
		if child.Annotations == nil {
			child.Annotations = map[string]string{}
		}
		child.Annotations[patchv1alpha1.AnnotationPromotionOverridden] = version
	}

	if err := r.Create(ctx, child); err != nil {
		if errors.IsAlreadyExists(err) {
			return child.Name, false, nil
		}
		return "", false, fmt.Errorf("failed to create PatchPlan %s: %w", child.Name, err)
	}
	if overridden {
		r.promotionEvent(parent, corev1.EventTypeWarning, "PromotionOverridden", "Talos %s was rolled out with a promotion override", version)
	}
	return child.Name, true, nil
}

// updateTemplateStatus sets the phase and message of an auto-update template, applying mutate to
// its autoUpdate status first, and patches only if something changed.
func (r *PatchPlanReconciler) updateTemplateStatus(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, phase patchv1alpha1.PatchPhase, message string, mutate func(*patchv1alpha1.AutoUpdateStatus)) error {
	original := patchPlan.DeepCopy()

	patchPlan.Status.Phase = phase
	patchPlan.Status.Message = message
	if patchPlan.Status.AutoUpdate == nil {
		patchPlan.Status.AutoUpdate = &patchv1alpha1.AutoUpdateStatus{}
	}
	if mutate != nil {
		mutate(patchPlan.Status.AutoUpdate)
	}

	if equality.Semantic.DeepEqual(original.Status, patchPlan.Status) {
		return nil
	}
	return r.Status().Patch(ctx, patchPlan, client.MergeFrom(original))
}

func phaseOrPending(phase patchv1alpha1.PatchPhase) patchv1alpha1.PatchPhase {
	if phase == "" {
		return patchv1alpha1.PatchPhasePending
	}
	return phase
}

func versionString(r *release.Release) string {
	if r == nil {
		return ""
	}
	return r.Version.String()
}
