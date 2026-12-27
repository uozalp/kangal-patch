package controllers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/promotion"
	"github.com/uozalp/kangal-patch/internal/release"
)

const promotionLookupTimeout = 20 * time.Second

// promotionStore opens repo with the dockerconfigjson of ref, a Secret in the operator namespace, or
// with the operator's own credentials when there is none. Credentials never appear in errors.
func (r *PatchPlanReconciler) promotionStore(ctx context.Context, repo string, ref *patchv1alpha1.SecretReference) (promotion.Store, error) {
	cfg := promotion.Config{Repository: repo}
	if ref != nil {
		if ref.Namespace != "" && ref.Namespace != r.Namespace {
			return nil, fmt.Errorf("promotion secretRef.namespace must be the operator namespace %q", r.Namespace)
		}
		var secret corev1.Secret
		if err := r.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: ref.Name}, &secret); err != nil {
			return nil, fmt.Errorf("failed to read promotion Secret %s: %w", ref.Name, err)
		}
		if cfg.DockerConfig = secret.Data[corev1.DockerConfigJsonKey]; len(cfg.DockerConfig) == 0 {
			return nil, fmt.Errorf("promotion Secret %s must hold %s", ref.Name, corev1.DockerConfigJsonKey)
		}
	}
	if r.NewPromotionStore != nil {
		return r.NewPromotionStore(ctx, cfg)
	}
	return promotion.NewOCI(cfg)
}

// publishPromotions records every version a child of the template rolled out to all nodes without a
// failure. A failure is reported in status and an Event and retried after requeueAutoUpdateRetry,
// however often the template is reconciled meanwhile; the rollout is never affected. It returns how
// long to wait for the retry, or 0 when none is needed.
func (r *PatchPlanReconciler) publishPromotions(ctx context.Context, tpl *patchv1alpha1.PatchPlan) (time.Duration, error) {
	spec := tpl.Spec.Target.AutoUpdate.Promotion
	if spec == nil || spec.Publish == nil {
		return 0, nil
	}
	state := promotionStateOf(tpl)
	if state.PublishError != "" && state.PublishFailedAt != nil {
		if wait := requeueAutoUpdateRetry - time.Since(state.PublishFailedAt.Time); wait > 0 {
			return wait, nil
		}
	}
	published := state.Published

	var children patchv1alpha1.PatchPlanList
	if err := r.List(ctx, &children, client.MatchingLabels{patchv1alpha1.LabelParentPlan: tpl.Name}); err != nil {
		return 0, fmt.Errorf("failed to list child PatchPlans: %w", err)
	}
	// A version can have several children (catch-up plans); one clean one is enough.
	due := map[string]*patchv1alpha1.PatchPlan{}
	for i := range children.Items {
		c := &children.Items[i]
		version := c.Spec.Target.TalosVersion
		if c.Status.Phase != patchv1alpha1.PatchPhaseCompleted || c.Status.FailedNodes > 0 || c.Status.CompletionTime == nil ||
			version == "" || slices.Contains(published, version) {
			continue
		}
		if prev := due[version]; prev == nil || c.Status.CompletionTime.Before(prev.Status.CompletionTime) {
			due[version] = c
		}
	}
	if len(due) == 0 && state.PublishError == "" {
		return 0, nil
	}

	var publishErr error
	store, err := r.promotionStore(ctx, spec.Publish.OCI, spec.Publish.SecretRef)
	if err != nil {
		publishErr = err
	}
	versions := make([]string, 0, len(due))
	for v := range due {
		versions = append(versions, v)
	}
	slices.Sort(versions)
	for _, version := range versions {
		if publishErr != nil {
			break
		}
		c := due[version]
		rec := promotion.Record{Stage: spec.Publish.Stage, Version: version, CompletedAt: c.Status.CompletionTime.Time, Nodes: c.Status.TotalNodes, PlanName: c.Name}
		if tpl.Spec.EtcdSnapshot != nil {
			rec.ClusterName = tpl.Spec.EtcdSnapshot.ClusterName
		}
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		created, err := store.Publish(pctx, rec)
		cancel()
		if err != nil {
			publishErr = fmt.Errorf("failed to publish %s: %w", version, err)
			break
		}
		published = append(published, version)
		if created {
			log.FromContext(ctx).Info("published promotion record", "stage", rec.Stage, "version", version)
			r.promotionEvent(tpl, corev1.EventTypeNormal, "PromotionPublished", "Recorded Talos %s as completed in stage %s", version, rec.Stage)
		}
	}

	message := ""
	var failedAt *metav1.Time
	if publishErr != nil {
		message = publishErr.Error()
		failedAt = &metav1.Time{Time: time.Now()}
		log.FromContext(ctx).Info("promotion publish failed", "error", message)
		r.promotionEvent(tpl, corev1.EventTypeWarning, "PromotionPublishFailed", "%s", message)
	}
	slices.Sort(published)
	err = r.updateTemplateStatus(ctx, tpl, tpl.Status.Phase, tpl.Status.Message, func(s *patchv1alpha1.AutoUpdateStatus) {
		p := promotionStatus(s)
		p.Published, p.PublishError, p.PublishFailedAt = published, message, failedAt
	})
	if publishErr != nil {
		return requeueAutoUpdateRetry, err
	}
	return 0, err
}

func (r *PatchPlanReconciler) promotionEvent(obj *patchv1alpha1.PatchPlan, eventType, reason, format string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(obj, nil, eventType, reason, "Promotion", format, args...)
	}
}

// promotionGate returns the release gate of the template's promotion.waitFor, or nil without one.
// It fails closed: a stage that cannot be read holds the release back. A stage that failed once is
// not asked again for later versions, so an unreachable registry costs one timeout, not one per
// release. The version override skips the lookups.
func (r *PatchPlanReconciler) promotionGate(ctx context.Context, tpl *patchv1alpha1.PatchPlan, override string, now time.Time) release.Gate {
	promo := tpl.Spec.Target.AutoUpdate.Promotion
	if promo == nil || len(promo.WaitFor) == 0 {
		return nil
	}
	stores := make([]promotion.Store, len(promo.WaitFor))
	stageErrs := make([]error, len(promo.WaitFor))
	for i, src := range promo.WaitFor {
		stores[i], stageErrs[i] = r.promotionStore(ctx, src.OCI, src.SecretRef)
	}

	return func(v release.Version) (string, string) {
		version := v.String()
		if version == override {
			return "", "promotion gate overridden by annotation"
		}
		var evidence []string
		for i, src := range promo.WaitFor {
			err := stageErrs[i]
			var rec promotion.Record
			if err == nil {
				lookupCtx, cancel := context.WithTimeout(ctx, promotionLookupTimeout)
				rec, err = stores[i].Lookup(lookupCtx, src.Stage, version)
				cancel()
			}
			switch {
			case errors.Is(err, promotion.ErrNotFound):
				return fmt.Sprintf("not yet completed in stage %s", src.Stage), ""
			case err != nil:
				stageErrs[i] = err
				return fmt.Sprintf("cannot read stage %s: %v", src.Stage, err), ""
			}
			if until := rec.CompletedAt.Add(src.Soak.Duration); now.Before(until) {
				return fmt.Sprintf("completed in stage %s %s, soak until %s", src.Stage, rec.CompletedAt.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339)), ""
			}
			evidence = append(evidence, fmt.Sprintf("completed in %s %s ago", src.Stage, roundAge(now.Sub(rec.CompletedAt))))
		}
		return "", strings.Join(evidence, ", ")
	}
}

func roundAge(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	}
	return "less than an hour"
}

// validOverride returns the override version, normalized, when it names a real release the plan may
// move to; otherwise it returns the reason it is ignored. An empty override returns "" for both.
func validOverride(annotation string, releases []release.Release, current release.Version, allow string) (version, ignored string) {
	if annotation == "" {
		return "", ""
	}
	v, err := release.ParseVersion(annotation)
	if err == nil && slices.ContainsFunc(releases, func(r release.Release) bool { return r.Version.Compare(v) == 0 }) && release.Permitted(current, v, allow) {
		return v.String(), ""
	}
	return "", fmt.Sprintf("override %s ignored: not an eligible release", annotation)
}

// heldBackLines formats the held releases, newest first.
func heldBackLines(held map[string]string) []string {
	versions := make([]string, 0, len(held))
	for v := range held {
		versions = append(versions, v)
	}
	slices.SortFunc(versions, func(a, b string) int {
		va, _ := release.ParseVersion(a)
		vb, _ := release.ParseVersion(b)
		return vb.Compare(va)
	})
	lines := make([]string, len(versions))
	for i, v := range versions {
		lines[i] = fmt.Sprintf("%s held back: %s", v, held[v])
	}
	return lines
}

// overrideNames reports whether the template's override annotation names version.
func overrideNames(tpl *patchv1alpha1.PatchPlan, version string) bool {
	v, err := release.ParseVersion(tpl.Annotations[patchv1alpha1.AnnotationPromotionOverride])
	return err == nil && v.String() == version
}

// promotionStatus returns the promotion status of s, creating it on first use.
func promotionStatus(s *patchv1alpha1.AutoUpdateStatus) *patchv1alpha1.PromotionStatus {
	if s.Promotion == nil {
		s.Promotion = &patchv1alpha1.PromotionStatus{}
	}
	return s.Promotion
}

// checkPromotionAccess verifies every promotion repository of the template and returns one line per
// problem, so a bad token is visible before it silently holds a release back. The repositories are
// probed concurrently, so an unreachable one costs one timeout rather than one per repository.
func (r *PatchPlanReconciler) checkPromotionAccess(ctx context.Context, tpl *patchv1alpha1.PatchPlan) []string {
	promo := tpl.Spec.Target.AutoUpdate.Promotion
	if promo == nil {
		return nil
	}
	type probe struct {
		label, oci string
		ref        *patchv1alpha1.SecretReference
		write      bool
		problem    string
	}
	var probes []*probe
	if p := promo.Publish; p != nil {
		probes = append(probes, &probe{label: "publish to", oci: p.OCI, ref: p.SecretRef, write: true})
	}
	for _, w := range promo.WaitFor {
		probes = append(probes, &probe{label: "waitFor stage " + w.Stage + " at", oci: w.OCI, ref: w.SecretRef})
	}

	var wg sync.WaitGroup
	for _, p := range probes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			store, err := r.promotionStore(ctx, p.oci, p.ref)
			if err == nil {
				checkCtx, cancel := context.WithTimeout(ctx, promotionLookupTimeout)
				defer cancel()
				err = store.Check(checkCtx, p.write)
			}
			if err != nil {
				p.problem = fmt.Sprintf("%s %s: %v", p.label, p.oci, err)
			}
		}()
	}
	wg.Wait()

	var problems []string
	for _, p := range probes {
		if p.problem != "" {
			problems = append(problems, p.problem)
		}
	}
	return problems
}
