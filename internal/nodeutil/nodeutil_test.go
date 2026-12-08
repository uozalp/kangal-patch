package nodeutil

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestListControlPlaneNodesReturnsOnlyControlPlane(t *testing.T) {
	node := func(name string, labels map[string]string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	c := fake.NewClientBuilder().WithObjects(
		node("cp-1", map[string]string{"node-role.kubernetes.io/control-plane": ""}),
		node("w-1", nil),
		node("cp-2", map[string]string{"node-role.kubernetes.io/control-plane": ""}),
	).Build()

	got, err := ListControlPlaneNodes(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "cp-1" || got[1].Name != "cp-2" {
		t.Fatalf("got %d nodes %v, want cp-1 and cp-2", len(got), got)
	}
}
