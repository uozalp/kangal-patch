package provisioner

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
)

func node(name, pool string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Labels: map[string]string{}}}
	if pool != "" {
		n.Labels[LabelNodePool] = pool
	}
	return n
}

func nodePool(name, class string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{"nodeClassRef": map[string]any{"name": class}}}},
	}}
	u.SetGroupVersionKind(nodePoolGVK)
	return u
}

func nodeClass(name string, amis ...string) *unstructured.Unstructured {
	var list []any
	for _, id := range amis {
		list = append(list, map[string]any{"id": id})
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": name},
		"status":   map[string]any{"amis": list},
	}}
	u.SetGroupVersionKind(ec2NodeClassGVK)
	return u
}

func newKarpenter(t *testing.T, objs ...client.Object) *Karpenter {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return &Karpenter{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()}
}

func get(t *testing.T, k *Karpenter, name string) corev1.Node {
	t.Helper()
	var n corev1.Node
	if err := k.Client.Get(context.Background(), types.NamespacedName{Name: name}, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestHoldIsIdempotentAndNeverTouchesAForeignHold(t *testing.T) {
	ctx := context.Background()
	foreign := node("foreign", "a")
	foreign.Annotations = map[string]string{AnnotationDoNotDisrupt: "true"}
	foreign.Labels[patchv1alpha1.LabelHeldBy] = "other"
	k := newKarpenter(t, node("n1", "a"), foreign)
	nodes := []corev1.Node{get(t, k, "n1"), get(t, k, "foreign")}

	if changed, err := k.Hold(ctx, "me", nodes); err != nil || !changed {
		t.Fatalf("changed=%t err=%v", changed, err)
	}
	nodes = []corev1.Node{get(t, k, "n1"), get(t, k, "foreign")}
	if changed, err := k.Hold(ctx, "me", nodes); err != nil || changed {
		t.Fatalf("second hold changed=%t err=%v, want no change", changed, err)
	}
	if n := get(t, k, "n1"); n.Annotations[AnnotationDoNotDisrupt] != "true" || n.Labels[patchv1alpha1.LabelHeldBy] != "me" {
		t.Fatalf("n1 = %v %v", n.Annotations, n.Labels)
	}

	err := k.Unhold(ctx, "me", nodes)
	if !errors.Is(err, ErrForeignHold) {
		t.Fatalf("err = %v, want ErrForeignHold for the foreign node", err)
	}
	if n := get(t, k, "n1"); n.Annotations[AnnotationDoNotDisrupt] != "" || n.Labels[patchv1alpha1.LabelHeldBy] != "" {
		t.Fatalf("n1 still held: %v %v", n.Annotations, n.Labels)
	}
	if n := get(t, k, "foreign"); n.Annotations[AnnotationDoNotDisrupt] != "true" || n.Labels[patchv1alpha1.LabelHeldBy] != "other" {
		t.Fatalf("foreign hold changed: %v %v", n.Annotations, n.Labels)
	}
}

func TestImageVisible(t *testing.T) {
	ctx := context.Background()
	k := newKarpenter(t, nodePool("a", "talos"), nodeClass("talos", "ami-old", "ami-new"))
	nodes := []corev1.Node{*node("n1", "a")}

	if ok, err := k.ImageVisible(ctx, nodes, []string{"ami-new"}); err != nil || !ok {
		t.Fatalf("ok=%t err=%v, want visible", ok, err)
	}
	if ok, err := k.ImageVisible(ctx, nodes, []string{"ami-new", "ami-arm"}); err != nil || ok {
		t.Fatalf("ok=%t err=%v, want not visible", ok, err)
	}
}

func TestState(t *testing.T) {
	ctx := context.Background()
	disrupted := node("d", "a")
	disrupted.Spec.Taints = []corev1.Taint{{Key: TaintDisrupted, Effect: corev1.TaintEffectNoSchedule}}
	k := newKarpenter(t, node("n1", "a"), disrupted)

	for _, tc := range []struct {
		name string
		uid  types.UID
		want State
	}{
		{"n1", "uid-n1", Waiting},
		{"n1", "recreated", Gone},
		{"missing", "uid-missing", Gone},
		{"d", "uid-d", Replacing},
	} {
		if got, err := k.State(ctx, tc.name, tc.uid); err != nil || got != tc.want {
			t.Errorf("State(%s, %s) = %s, %v, want %s", tc.name, tc.uid, got, err, tc.want)
		}
	}
}

func TestPreflightBlastRadius(t *testing.T) {
	ctx := context.Background()
	objs := []client.Object{
		nodePool("a", "talos"), nodePool("b", "talos"), nodePool("other", "other-class"),
		node("a-1", "a"), node("b-1", "b"), node("o-1", "other"), node("cp-1", ""),
	}
	k := newKarpenter(t, objs...)
	cp := []corev1.Node{get(t, k, "cp-1")}

	err := k.Preflight(ctx, "me", []corev1.Node{get(t, k, "a-1")}, cp)
	if err == nil || !strings.Contains(err.Error(), "b-1") || strings.Contains(err.Error(), "o-1") {
		t.Fatalf("err = %v, want b-1 (same EC2NodeClass) reported, not o-1", err)
	}
	if err := k.Preflight(ctx, "me", []corev1.Node{get(t, k, "a-1"), get(t, k, "b-1")}, cp); err != nil {
		t.Fatalf("err = %v, want pass", err)
	}
	if err := k.Preflight(ctx, "me", []corev1.Node{get(t, k, "cp-1")}, []corev1.Node{get(t, k, "o-1")}); err == nil ||
		!strings.Contains(err.Error(), "no karpenter.sh/nodepool label: cp-1") || !strings.Contains(err.Error(), "in-place group are managed by Karpenter") {
		t.Fatalf("err = %v, want label errors", err)
	}
}
