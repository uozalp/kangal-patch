package controllers

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/healthcheck"
)

const (
	reasonInvalidHealthCheck = "InvalidHealthCheck"

	healthCheckMinInterval = 15 * time.Second
	healthCheckMaxInterval = 5 * time.Minute
	// A result not refreshed for this long (plan paused, outside the maintenance window) is not
	// trusted as the start of a stableFor or healthGate.timeout period.
	healthCheckStaleAfter = 2 * healthCheckMaxInterval
)

// scopedHealthCheck is a health check together with the group declaring it ("" for plan-wide).
type scopedHealthCheck struct {
	group string
	patchv1alpha1.HealthCheck
}

// healthChecksFor returns the plan-wide checks followed by the checks of group.
func healthChecksFor(spec *patchv1alpha1.PatchPlanSpec, group string) []scopedHealthCheck {
	var checks []scopedHealthCheck
	for _, c := range spec.HealthChecks {
		checks = append(checks, scopedHealthCheck{HealthCheck: c})
	}
	for _, c := range spec.Groups[group].HealthChecks {
		checks = append(checks, scopedHealthCheck{group: group, HealthCheck: c})
	}
	return checks
}

// activeHealthChecks is healthChecksFor without the skipAfterPreHooks checks once a pre hook of the
// plan or of group, or one of nodeHooks' preNode hooks, has started.
func activeHealthChecks(patchPlan *patchv1alpha1.PatchPlan, group string, nodeHooks []patchv1alpha1.HookStatus) []scopedHealthCheck {
	checks := healthChecksFor(&patchPlan.Spec, group)
	preNodeStarted := slices.ContainsFunc(nodeHooks, func(h patchv1alpha1.HookStatus) bool { return h.Stage == patchv1alpha1.HookPreNode })
	if !preHooksStarted(&patchPlan.Status, group) && !preNodeStarted {
		return checks
	}
	return slices.DeleteFunc(checks, func(c scopedHealthCheck) bool { return c.SkipAfterPreHooks })
}

// checkHealthCheckExpressions fails preflight for any health check expression that does not compile.
func checkHealthCheckExpressions(spec *patchv1alpha1.PatchPlanSpec, res *preflightResult) {
	checks := healthChecksFor(spec, "")
	for group, g := range spec.Groups {
		for _, c := range g.HealthChecks {
			checks = append(checks, scopedHealthCheck{group: group, HealthCheck: c})
		}
	}
	failed := false
	for _, c := range checks {
		if _, err := healthcheck.Compile(c.Expr); err != nil {
			res.fail(reasonInvalidHealthCheck, "health check %q: %v", checkName(c), err)
			failed = true
		}
	}
	if len(checks) > 0 && !failed {
		res.pass("%d health check expression(s) compile", len(checks))
	}
}

func checkName(c scopedHealthCheck) string {
	if c.group == "" {
		return c.Description
	}
	return c.group + "/" + c.Description
}

// gateOnHealthChecks evaluates the plan-wide checks and those of group, records the results in
// status and returns how long to wait before re-evaluating, or zero when scheduling may proceed.
// A failing check only holds the run; each time checks keep failing longer than the group's
// healthGate.timeout, status.healthCheckFailures grows by one, which failurePolicy counts like a
// failed node, and the wait restarts.
func (r *PatchPlanReconciler) gateOnHealthChecks(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, group string) (time.Duration, error) {
	checks := activeHealthChecks(patchPlan, group, nil)
	if len(checks) == 0 && len(patchPlan.Status.HealthChecks) == 0 {
		return 0, nil
	}

	_, timeout := patchPlan.HealthGateFor(group)
	now := time.Now()
	results := make([]patchv1alpha1.HealthCheckStatus, 0, len(checks))
	var wait time.Duration
	var blocking []string
	timedOut := false

	for _, c := range checks {
		passing, message := evaluateHealthCheck(ctx, r.Client, c.HealthCheck)
		result := patchv1alpha1.HealthCheckStatus{
			Group:              c.group,
			Description:        c.Description,
			Passing:            passing,
			Message:            message,
			LastTransitionTime: metav1.NewTime(now),
			LastProbeTime:      metav1.NewTime(now),
		}
		prev := findHealthCheckStatus(patchPlan.Status.HealthChecks, c.group, c.Description)
		if prev != nil && prev.Passing == passing && now.Sub(prev.LastProbeTime.Time) < healthCheckStaleAfter {
			result.LastTransitionTime = prev.LastTransitionTime
		}
		since := now.Sub(result.LastTransitionTime.Time)

		switch {
		case passing && c.StableFor != nil && since < c.StableFor.Duration:
			remaining := c.StableFor.Duration - since
			blocking = append(blocking, fmt.Sprintf("%s: passing, must stay passing for another %s", checkName(c), remaining.Round(time.Second)))
			wait = minWait(wait, remaining)
		case passing:
			if prev != nil && !prev.Passing {
				r.event(patchPlan, corev1.EventTypeNormal, "HealthChecksPassed", "health check %q passes", checkName(c))
			}
		default:
			if result.LastTransitionTime.Time.Equal(now) {
				r.event(patchPlan, corev1.EventTypeWarning, "HealthChecksFailed", "health check %q fails: %s", checkName(c), message)
			}
			if since >= timeout {
				timedOut = true
			}
			blocking = append(blocking, checkName(c)+": "+result.Message)
			// Backs off by doubling the interval as the failure ages.
			wait = minWait(wait, min(max(since, healthCheckMinInterval), healthCheckMaxInterval))
		}
		results = append(results, result)
	}

	failures := 0
	if timedOut {
		failures = 1
		// Restart the wait of every failing check, so one stuck wait counts once.
		for i := range results {
			if !results[i].Passing {
				results[i].LastTransitionTime = metav1.NewTime(now)
			}
		}
		r.event(patchPlan, corev1.EventTypeWarning, "HealthChecksFailed", "health checks failing longer than healthGate.timeout %s, counted as a failure", timeout)
		wait = healthCheckMinInterval
	}

	if len(blocking) > 0 {
		log.FromContext(ctx).Info("waiting for health checks", "failing", blocking, "timedOut", timedOut)
	}
	return wait, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		s.HealthChecks = results
		s.HealthCheckFailures += failures
		if len(blocking) > 0 {
			s.Message = "HealthChecking: " + strings.Join(blocking, "; ")
		}
		if timedOut {
			s.Message += fmt.Sprintf(" (failing longer than healthGate.timeout %s, counted as a failure)", timeout)
		}
	})
}

func minWait(current, d time.Duration) time.Duration {
	if current == 0 || d < current {
		return d
	}
	return current
}

func findHealthCheckStatus(statuses []patchv1alpha1.HealthCheckStatus, group, description string) *patchv1alpha1.HealthCheckStatus {
	for i := range statuses {
		if statuses[i].Group == group && statuses[i].Description == description {
			return &statuses[i]
		}
	}
	return nil
}

// evaluateHealthCheck reports whether every object the check selects satisfies its expression.
// Any error (invalid expression, object missing, API error) counts as failing.
func evaluateHealthCheck(ctx context.Context, reader client.Reader, c patchv1alpha1.HealthCheck) (bool, string) {
	prg, err := healthcheck.Compile(c.Expr)
	if err != nil {
		return false, "invalid expression: " + err.Error()
	}

	// Unstructured reads bypass the cache, so no informer is started for the checked kinds.
	// shortcut: one API call per check per evaluation; add a cache if checks become numerous.
	gvk := schema.FromAPIVersionAndKind(c.APIVersion, c.Kind)
	var objs []unstructured.Unstructured
	if c.Name != "" {
		var obj unstructured.Unstructured
		obj.SetGroupVersionKind(gvk)
		if err := reader.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: c.Name}, &obj); err != nil {
			return false, err.Error()
		}
		objs = append(objs, obj)
	} else {
		selector, err := metav1.LabelSelectorAsSelector(c.LabelSelector)
		if err != nil {
			return false, "invalid labelSelector: " + err.Error()
		}
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(c.Kind + "List"))
		if err := reader.List(ctx, &list, client.InNamespace(c.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return false, err.Error()
		}
		if len(list.Items) == 0 {
			return false, "no objects match the labelSelector"
		}
		objs = list.Items
	}

	for i := range objs {
		ok, err := healthcheck.Eval(prg, objs[i].Object)
		if err != nil {
			return false, fmt.Sprintf("%s: %v", objs[i].GetName(), err)
		}
		if !ok {
			return false, objs[i].GetName() + ": expression is false"
		}
	}
	return true, ""
}

// failingHealthCheck evaluates the plan-wide checks and those of group once, ignoring stableFor, and
// returns why the first failing one fails, or "" when all pass. nodeHooks are the node's hooks.
func failingHealthCheck(ctx context.Context, reader client.Reader, patchPlan *patchv1alpha1.PatchPlan, group string, nodeHooks []patchv1alpha1.HookStatus) string {
	for _, c := range activeHealthChecks(patchPlan, group, nodeHooks) {
		if passing, message := evaluateHealthCheck(ctx, reader, c.HealthCheck); !passing {
			return fmt.Sprintf("health check %q: %s", checkName(c), message)
		}
	}
	return ""
}

// event records a Kubernetes Event on the plan when a recorder is configured.
func (r *PatchPlanReconciler) event(patchPlan *patchv1alpha1.PatchPlan, eventType, reason, format string, args ...any) {
	recordEvent(r.Recorder, patchPlan, eventType, reason, format, args...)
}

func recordEvent(recorder events.EventRecorder, obj runtime.Object, eventType, reason, format string, args ...any) {
	if recorder == nil {
		return
	}
	recorder.Eventf(obj, nil, eventType, reason, "HealthCheck", format, args...)
}
