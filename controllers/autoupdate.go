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
	"github.com/uozalp/kangal-patch/internal/patchutil"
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

// reconcileAutoUpdate handles an auto-update template. It never patches nodes: when a newer release
// qualifies and no earlier child plan is still unfinished, it creates a child PatchPlan with
// target.talosVersion set, which then runs through the normal flow.
func (r *PatchPlanReconciler) reconcileAutoUpdate(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan) (ctrl.Result, error) {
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
	current, result, err := r.checkForRelease(checkCtx, patchPlan, spec)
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
		if err := r.announceRelease(ctx, patchPlan, announce, current); err != nil {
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
	}

	err = r.updateTemplateStatus(ctx, patchPlan, patchv1alpha1.PatchPhaseWatching, message, func(s *patchv1alpha1.AutoUpdateStatus) {
		s.LastCheckTime = &metav1.Time{Time: time.Now()}
		s.CurrentVersion = current.String()
		s.LatestVersion = versionString(result.Latest)
		s.PendingVersion = versionString(result.Pending)
		if createdPlan != "" {
			s.LastCreatedPlan = createdPlan
		}
	})
	return ctrl.Result{RequeueAfter: interval}, err
}

// checkForRelease determines the lowest Talos version on the selected nodes and which release, if
// any, should replace it.
func (r *PatchPlanReconciler) checkForRelease(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, spec *patchv1alpha1.AutoUpdateSpec) (release.Version, release.Result, error) {
	nodes, err := nodeutil.ListMatchingNodes(ctx, r.Client, patchPlan.Spec.NodeSelector)
	if err != nil {
		return release.Version{}, release.Result{}, err
	}
	rollout, err := scheduling.Resolve(nodes, patchPlan.Spec)
	if err != nil {
		return release.Version{}, release.Result{}, err
	}
	targetNodes := rollout.Nodes()
	if len(targetNodes) == 0 {
		return release.Version{}, release.Result{}, fmt.Errorf("nodeSelector and strategy.order matched no nodes")
	}

	current, err := r.lowestTalosVersion(ctx, patchPlan, targetNodes)
	if err != nil {
		return release.Version{}, release.Result{}, err
	}

	releases, err := r.Releases.List(ctx)
	if err != nil {
		return release.Version{}, release.Result{}, err
	}

	var exclude map[string]bool
	if spec.SlackApprovalEnabled() && patchPlan.Status.AutoUpdate != nil {
		exclude = slack.Excluded(patchPlan.Status.AutoUpdate.Approval)
	}
	return current, release.Select(releases, current, spec.Allow, spec.MinReleaseAge.Duration, time.Now(), exclude), nil
}

// lowestTalosVersion returns the lowest version reported by the Talos API across nodes.
func (r *PatchPlanReconciler) lowestTalosVersion(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, nodes []corev1.Node) (release.Version, error) {
	talosClient, closeTalos, err := openTalos(ctx, r.Client, r.Namespace, patchPlan)
	if err != nil {
		return release.Version{}, err
	}
	defer closeTalos()

	var lowest release.Version
	for i := range nodes {
		probe, err := probeNode(ctx, talosClient, &nodes[i], false)
		if err != nil {
			return release.Version{}, fmt.Errorf("node %s is not reachable via the Talos API: %w", nodes[i].Name, err)
		}
		v, err := release.ParseVersion(probe.version)
		if err != nil {
			return release.Version{}, fmt.Errorf("node %s: %w", nodes[i].Name, err)
		}
		if i == 0 || v.Compare(lowest) < 0 {
			lowest = v
		}
	}
	return lowest, nil
}

func childPlanName(parent *patchv1alpha1.PatchPlan, version string) string {
	return fmt.Sprintf("%s-%s", parent.Name, version)
}

// createChildPlan creates the PatchPlan that rolls out version. The child deliberately has no owner
// reference, so deleting the template leaves its plans and their PatchJobs in place. It reports
// false if the plan already exists. A non-nil approvalMessage is the Slack release message, in whose thread the
// plan reports its progress.
func (r *PatchPlanReconciler) createChildPlan(ctx context.Context, parent *patchv1alpha1.PatchPlan, version string, approvalMessage *patchv1alpha1.SlackMessageRef) (string, bool, error) {
	child := &patchv1alpha1.PatchPlan{
		ObjectMeta: metav1.ObjectMeta{
			Name:   childPlanName(parent, version),
			Labels: map[string]string{patchv1alpha1.LabelParentPlan: parent.Name},
		},
		Spec: *parent.Spec.DeepCopy(),
	}
	if approvalMessage != nil && approvalMessage.MessageTS != "" {
		child.Annotations = map[string]string{
			patchv1alpha1.AnnotationSlackChannel: approvalMessage.ChannelID,
			patchv1alpha1.AnnotationSlackThread:  approvalMessage.MessageTS,
		}
	}
	child.Spec.Target.AutoUpdate = nil
	child.Spec.Target.TalosVersion = version
	child.Spec.Paused = false
	child.Spec.Cancelled = false

	if err := r.Create(ctx, child); err != nil {
		if errors.IsAlreadyExists(err) {
			return child.Name, false, nil
		}
		return "", false, fmt.Errorf("failed to create PatchPlan %s: %w", child.Name, err)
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
	return patchutil.PatchStatus(ctx, r.Status(), original, patchPlan)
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
