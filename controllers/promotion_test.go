package controllers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/promotion"
	"github.com/uozalp/kangal-patch/internal/release"
	"github.com/uozalp/kangal-patch/internal/slack"
)

type fakePromotionStore struct {
	records   map[string]promotion.Record
	err       error
	publishes int
	lookups   int
}

func (f *fakePromotionStore) Publish(_ context.Context, rec promotion.Record) (bool, error) {
	f.publishes++
	if f.err != nil {
		return false, f.err
	}
	tag := promotion.Tag(rec.Stage, rec.Version)
	if _, ok := f.records[tag]; ok {
		return false, nil
	}
	f.records[tag] = rec
	return true, nil
}

func (f *fakePromotionStore) Lookup(_ context.Context, stage, version string) (promotion.Record, error) {
	f.lookups++
	if f.err != nil {
		return promotion.Record{}, f.err
	}
	if rec, ok := f.records[promotion.Tag(stage, version)]; ok {
		return rec, nil
	}
	return promotion.Record{}, promotion.ErrNotFound
}

func (f *fakePromotionStore) Check(context.Context, bool) error { return f.err }

func publishingTemplate() *patchv1alpha1.PatchPlan {
	tpl := autoUpdateTemplate()
	tpl.Spec.Target.AutoUpdate.Promotion = &patchv1alpha1.PromotionSpec{
		Publish: &patchv1alpha1.PromotionPublish{Stage: "test", OCI: "registry.example/promotions"},
	}
	return tpl
}

func finishedChild(name, version string, failedNodes int) *patchv1alpha1.PatchPlan {
	c := completedChild(name, version)
	c.Status.TotalNodes, c.Status.FailedNodes = 3, failedNodes
	c.Status.CompletionTime = &metav1.Time{Time: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)}
	return c
}

func TestPublishPromotions(t *testing.T) {
	ctx := context.Background()
	failedPlan := finishedChild("auto-v1.14.9", "v1.14.9", 0)
	failedPlan.Status.Phase = patchv1alpha1.PatchPhaseFailed
	tpl := publishingTemplate()
	r := testReconciler(t, tpl, finishedChild("auto-v1.14.8", "v1.14.8", 0), finishedChild("auto-v1.14.7", "v1.14.7", 1), failedPlan)
	store := &fakePromotionStore{records: map[string]promotion.Record{}}
	r.NewPromotionStore = func(context.Context, promotion.Config) (promotion.Store, error) { return store, nil }

	if retry, err := r.publishPromotions(ctx, tpl); err != nil || retry != 0 {
		t.Fatalf("retry=%s err=%v", retry, err)
	}
	if len(store.records) != 1 {
		t.Fatalf("records = %v, want only the clean completed plan", store.records)
	}
	rec := store.records["test-v1.14.8"]
	if rec.PlanName != "auto-v1.14.8" || rec.Nodes != 3 || rec.CompletedAt.Day() != 18 {
		t.Fatalf("record = %+v", rec)
	}
	if got := tpl.Status.AutoUpdate.Promotion.Published; len(got) != 1 || got[0] != "v1.14.8" {
		t.Fatalf("status published = %v", got)
	}

	// Already published versions are not published again.
	store.err = errors.New("must not be called")
	if retry, err := r.publishPromotions(ctx, tpl); err != nil || retry != 0 {
		t.Fatalf("second run: retry=%s err=%v", retry, err)
	}
}

func TestPublishPromotionsErrorIsReportedAndRetried(t *testing.T) {
	ctx := context.Background()
	tpl := publishingTemplate()
	r := testReconciler(t, tpl, finishedChild("auto-v1.14.8", "v1.14.8", 0))
	store := &fakePromotionStore{records: map[string]promotion.Record{}, err: errors.New("denied")}
	r.NewPromotionStore = func(context.Context, promotion.Config) (promotion.Store, error) { return store, nil }

	retry, err := r.publishPromotions(ctx, tpl)
	if err != nil || retry != requeueAutoUpdateRetry {
		t.Fatalf("retry=%s err=%v, want a retry in %s", retry, err, requeueAutoUpdateRetry)
	}
	if p := tpl.Status.AutoUpdate.Promotion; p.PublishError == "" || p.PublishFailedAt == nil {
		t.Fatalf("status = %+v, want the error and its time", p)
	}

	// Reconciles before the retry time must not try again, however often they happen.
	store.err = nil
	retry, err = r.publishPromotions(ctx, tpl)
	if err != nil || retry <= 0 || retry > requeueAutoUpdateRetry || store.publishes != 1 {
		t.Fatalf("retry=%s err=%v publishes=%d, want to wait without publishing", retry, err, store.publishes)
	}

	failedAt := metav1.NewTime(time.Now().Add(-requeueAutoUpdateRetry - time.Second))
	tpl.Status.AutoUpdate.Promotion.PublishFailedAt = &failedAt
	if retry, err := r.publishPromotions(ctx, tpl); err != nil || retry != 0 {
		t.Fatalf("retry=%s err=%v, want success", retry, err)
	}
	if p := tpl.Status.AutoUpdate.Promotion; p.PublishError != "" || p.PublishFailedAt != nil || len(p.Published) != 1 {
		t.Fatalf("status = %+v", p)
	}
}

func TestPublishPromotionsDisabledWithoutPublish(t *testing.T) {
	tpl := autoUpdateTemplate()
	r := testReconciler(t, tpl, finishedChild("auto-v1.14.8", "v1.14.8", 0))
	if retry, err := r.publishPromotions(context.Background(), tpl); err != nil || retry != 0 || tpl.Status.AutoUpdate != nil {
		t.Fatalf("retry=%s err=%v status=%+v", retry, err, tpl.Status.AutoUpdate)
	}
}

type staticReleases []release.Release

func (s staticReleases) List(context.Context) ([]release.Release, error) { return s, nil }

func gatedTemplate(waitFor ...patchv1alpha1.PromotionSource) *patchv1alpha1.PatchPlan {
	tpl := autoUpdateTemplate()
	tpl.Spec.Target.AutoUpdate.Promotion = &patchv1alpha1.PromotionSpec{WaitFor: waitFor}
	return tpl
}

func gateSource(stage string, soak time.Duration) patchv1alpha1.PromotionSource {
	return patchv1alpha1.PromotionSource{Stage: stage, OCI: "registry.example/" + stage, Soak: metav1.Duration{Duration: soak}}
}

// gatedReconciler serves one old release, v1.14.8, and the given promotion records.
func gatedReconciler(t *testing.T, tpl *patchv1alpha1.PatchPlan, records ...promotion.Record) *PatchPlanReconciler {
	t.Helper()
	r := testReconciler(t, tpl)
	r.Releases = staticReleases{{Version: mustVersion(t, "v1.14.8"), PublishedAt: time.Now().Add(-30 * 24 * time.Hour)}}
	store := &fakePromotionStore{records: map[string]promotion.Record{}}
	for _, rec := range records {
		store.records[promotion.Tag(rec.Stage, rec.Version)] = rec
	}
	r.NewPromotionStore = func(context.Context, promotion.Config) (promotion.Store, error) { return store, nil }
	return r
}

func check(t *testing.T, r *PatchPlanReconciler, tpl *patchv1alpha1.PatchPlan) (release.Result, string) {
	t.Helper()
	_, res, ignored, err := r.checkForRelease(context.Background(), tpl, tpl.Spec.Target.AutoUpdate, map[string]release.Version{"n": mustVersion(t, "v1.14.0")})
	if err != nil {
		t.Fatal(err)
	}
	return res, ignored
}

func TestPromotionGate(t *testing.T) {
	day := 24 * time.Hour
	done := func(stage string, ago time.Duration) promotion.Record {
		return promotion.Record{Stage: stage, Version: "v1.14.8", CompletedAt: time.Now().Add(-ago)}
	}
	tests := []struct {
		name     string
		waitFor  []patchv1alpha1.PromotionSource
		records  []promotion.Record
		wantHeld string // substring of the held reason, empty when the release is taken
	}{
		{name: "not promoted", waitFor: []patchv1alpha1.PromotionSource{gateSource("test", 0)}, wantHeld: "not yet completed in stage test"},
		{name: "soaking", waitFor: []patchv1alpha1.PromotionSource{gateSource("test", 72*time.Hour)}, records: []promotion.Record{done("test", day)}, wantHeld: "soak until"},
		{name: "promoted and soaked", waitFor: []patchv1alpha1.PromotionSource{gateSource("test", 72*time.Hour)}, records: []promotion.Record{done("test", 4*day)}},
		{name: "every stage is required", waitFor: []patchv1alpha1.PromotionSource{gateSource("dev", 0), gateSource("test", 0)}, records: []promotion.Record{done("dev", 2*day)}, wantHeld: "not yet completed in stage test"},
		{name: "all stages promoted", waitFor: []patchv1alpha1.PromotionSource{gateSource("dev", 0), gateSource("test", 0)}, records: []promotion.Record{done("dev", 2*day), done("test", 2*day)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tpl := gatedTemplate(tt.waitFor...)
			res, _ := check(t, gatedReconciler(t, tpl, tt.records...), tpl)
			if tt.wantHeld == "" {
				if res.Target == nil || res.Evidence == "" {
					t.Fatalf("target=%v evidence=%q, want the release taken with evidence", res.Target, res.Evidence)
				}
				return
			}
			if res.Target != nil || !strings.Contains(res.Held["v1.14.8"], tt.wantHeld) {
				t.Fatalf("target=%v held=%v, want held with %q", res.Target, res.Held, tt.wantHeld)
			}
			if lines := heldBackLines(res.Held); !strings.HasPrefix(lines[0], "v1.14.8 held back: ") {
				t.Fatalf("lines = %v", lines)
			}
		})
	}
}

func TestPromotionGateFailsClosed(t *testing.T) {
	tpl := gatedTemplate(gateSource("test", 0))
	r := gatedReconciler(t, tpl)
	r.NewPromotionStore = func(context.Context, promotion.Config) (promotion.Store, error) {
		return &fakePromotionStore{err: errors.New("unauthorized")}, nil
	}
	if res, _ := check(t, r, tpl); res.Target != nil || !strings.Contains(res.Held["v1.14.8"], "cannot read stage test") {
		t.Fatalf("target=%v held=%v, want the release held back", res.Target, res.Held)
	}

	tpl.Spec.Target.AutoUpdate.Promotion.WaitFor[0].SecretRef = &patchv1alpha1.SecretReference{Name: "missing"}
	r = gatedReconciler(t, tpl)
	if res, _ := check(t, r, tpl); res.Target != nil || !strings.Contains(res.Held["v1.14.8"], "missing") {
		t.Fatalf("target=%v held=%v, want a missing Secret to hold the release back", res.Target, res.Held)
	}
}

func TestPromotionGateAsksAnUnreadableStageOnce(t *testing.T) {
	tpl := gatedTemplate(gateSource("test", 0))
	r := gatedReconciler(t, tpl)
	old := time.Now().Add(-30 * 24 * time.Hour)
	r.Releases = staticReleases{
		{Version: mustVersion(t, "v1.14.6"), PublishedAt: old},
		{Version: mustVersion(t, "v1.14.7"), PublishedAt: old},
		{Version: mustVersion(t, "v1.14.8"), PublishedAt: old},
	}
	store := &fakePromotionStore{records: map[string]promotion.Record{}, err: errors.New("timeout")}
	r.NewPromotionStore = func(context.Context, promotion.Config) (promotion.Store, error) { return store, nil }

	res, _ := check(t, r, tpl)
	if res.Target != nil || len(res.Held) != 3 || store.lookups != 1 {
		t.Fatalf("target=%v held=%v lookups=%d, want all held after a single lookup", res.Target, res.Held, store.lookups)
	}
	if !strings.Contains(res.Held["v1.14.6"], "timeout") {
		t.Fatalf("held = %v, want the lookup error as the reason", res.Held)
	}

	// A missing record says nothing about the other versions, so each is looked up.
	store.err, store.lookups = nil, 0
	if res, _ = check(t, r, tpl); res.Target != nil || len(res.Held) != 3 || store.lookups != 3 {
		t.Fatalf("target=%v held=%v lookups=%d, want one lookup per version", res.Target, res.Held, store.lookups)
	}
}

func TestPromotionOverride(t *testing.T) {
	tpl := gatedTemplate(gateSource("test", 0))
	tpl.Annotations = map[string]string{patchv1alpha1.AnnotationPromotionOverride: "v1.14.8"}
	r := gatedReconciler(t, tpl)

	res, ignored := check(t, r, tpl)
	if res.Target == nil || ignored != "" || res.Evidence == "" {
		t.Fatalf("target=%v ignored=%q, want the override to pass the gate", res.Target, ignored)
	}

	tpl.Annotations[patchv1alpha1.AnnotationPromotionOverride] = "v1.14.10"
	if res, ignored = check(t, r, tpl); res.Target != nil || ignored != "override v1.14.10 ignored: not an eligible release" {
		t.Fatalf("target=%v ignored=%q, want an unknown version ignored", res.Target, ignored)
	}

	// Only the promotion gate is bypassed: a release younger than minReleaseAge stays pending.
	tpl.Annotations[patchv1alpha1.AnnotationPromotionOverride] = "v1.14.8"
	tpl.Spec.Target.AutoUpdate.MinReleaseAge = metav1.Duration{Duration: 90 * 24 * time.Hour}
	if res, _ = check(t, r, tpl); res.Target != nil || res.Pending == nil {
		t.Fatalf("target=%v pending=%v, want minReleaseAge still applied", res.Target, res.Pending)
	}
}

func TestPromotionOverrideWithSlackApproval(t *testing.T) {
	ctx := context.Background()
	tpl := gatedTemplate(gateSource("test", 0))
	tpl.Spec.Target.AutoUpdate.Approval = &patchv1alpha1.ApprovalSpec{Slack: &patchv1alpha1.SlackApprovalSpec{Enabled: true}}
	tpl.Annotations = map[string]string{patchv1alpha1.AnnotationPromotionOverride: "v1.14.8"}
	r, n := approvalTestReconciler(t, tpl)
	r.Releases = staticReleases{{Version: mustVersion(t, "v1.14.8"), PublishedAt: time.Now().Add(-30 * 24 * time.Hour)}}
	store := &fakePromotionStore{records: map[string]promotion.Record{}}
	r.NewPromotionStore = func(context.Context, promotion.Config) (promotion.Store, error) { return store, nil }

	withoutOverride := tpl.DeepCopy()
	withoutOverride.Annotations = nil
	if res, _ := check(t, r, withoutOverride); res.Target != nil {
		t.Fatalf("target = %v, want the gate to hold the release without an override", res.Target)
	}

	res, _ := check(t, r, tpl)
	if res.Target == nil || res.Evidence == "" {
		t.Fatalf("target=%v evidence=%q, want the override to pass the gate", res.Target, res.Evidence)
	}
	if err := r.announceRelease(ctx, tpl, res.Target, mustVersion(t, "v1.14.0"), res.Evidence); err != nil || n.posts != 1 {
		t.Fatalf("err=%v posts=%d, want the release announced", err, n.posts)
	}
	if cur := currentApproval(tpl); cur == nil || cur.PromotionNote != res.Evidence {
		t.Fatalf("current = %+v, want the override evidence as promotion note", cur)
	}

	if err := r.updateApproval(ctx, tpl, func(st *patchv1alpha1.ApprovalStatus) error {
		_, err := slack.Apply(st.Current, []string{"U1"}, "U1", slack.Approve, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	name, err := r.syncApproval(ctx, tpl, true)
	if err != nil || name != "auto-v1.14.8" {
		t.Fatalf("name=%q err=%v, want the approved child created", name, err)
	}
	var child, stored patchv1alpha1.PatchPlan
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &child); err != nil {
		t.Fatal(err)
	}
	if child.Annotations[patchv1alpha1.AnnotationPromotionOverridden] != "v1.14.8" {
		t.Fatalf("child annotations = %v, want it marked overridden", child.Annotations)
	}
	if err := r.Get(ctx, types.NamespacedName{Name: tpl.Name}, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Annotations[patchv1alpha1.AnnotationPromotionOverride] != "v1.14.8" {
		t.Fatalf("template annotations = %v, want the override left in place", stored.Annotations)
	}
}

func TestCreateChildPlanMarksOverride(t *testing.T) {
	ctx := context.Background()
	tpl := gatedTemplate(gateSource("test", 0))
	tpl.Annotations = map[string]string{patchv1alpha1.AnnotationPromotionOverride: "v1.14.8"}
	r := gatedReconciler(t, tpl)

	if _, created, err := r.createChildPlan(ctx, tpl, "v1.14.7", nil); err != nil || !created {
		t.Fatalf("created=%t err=%v", created, err)
	}
	var other patchv1alpha1.PatchPlan
	if err := r.Get(ctx, types.NamespacedName{Name: childPlanName(tpl, "v1.14.7")}, &other); err != nil {
		t.Fatal(err)
	}
	if _, ok := other.Annotations[patchv1alpha1.AnnotationPromotionOverridden]; ok {
		t.Fatalf("child of another version marked overridden: %v", other.Annotations)
	}

	name, created, err := r.createChildPlan(ctx, tpl, "v1.14.8", nil)
	if err != nil || !created {
		t.Fatalf("created=%t err=%v", created, err)
	}
	var child patchv1alpha1.PatchPlan
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &child); err != nil {
		t.Fatal(err)
	}
	if child.Annotations[patchv1alpha1.AnnotationPromotionOverridden] != "v1.14.8" {
		t.Fatalf("child annotations = %v", child.Annotations)
	}
	// The operator never edits the user's annotation.
	var stored patchv1alpha1.PatchPlan
	if err := r.Get(ctx, types.NamespacedName{Name: tpl.Name}, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Annotations[patchv1alpha1.AnnotationPromotionOverride] != "v1.14.8" {
		t.Fatalf("template annotations = %v, want the override left in place", stored.Annotations)
	}
}

func TestCheckPromotionAccess(t *testing.T) {
	tpl := publishingTemplate()
	tpl.Spec.Target.AutoUpdate.Promotion.WaitFor = []patchv1alpha1.PromotionSource{gateSource("dev", 0)}
	r := gatedReconciler(t, tpl)
	if got := r.checkPromotionAccess(context.Background(), tpl); len(got) != 0 {
		t.Fatalf("problems = %v, want none", got)
	}

	tpl.Spec.Target.AutoUpdate.Promotion.Publish.SecretRef = &patchv1alpha1.SecretReference{Name: "missing"}
	got := r.checkPromotionAccess(context.Background(), tpl)
	if len(got) != 1 || !strings.Contains(got[0], "publish to registry.example/promotions") {
		t.Fatalf("problems = %v, want the missing Secret reported", got)
	}
}
