package controllers

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
)

func TestResolveTalosConfigRejectsForeignNamespace(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "talos", Namespace: "other"},
		Data:       map[string][]byte{"ca.crt": nil, "tls.crt": nil, "tls.key": nil},
	}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(secret).Build()
	plan := &patchv1alpha1.PatchPlan{Spec: patchv1alpha1.PatchPlanSpec{TalosConfig: patchv1alpha1.TalosConfig{
		SecretRef: &patchv1alpha1.SecretReference{Name: "talos", Namespace: "other"},
	}}}

	if _, err := resolveTalosConfig(context.Background(), c, "ns", plan); err == nil || !strings.Contains(err.Error(), "operator namespace") {
		t.Fatalf("want operator-namespace rejection, got %v", err)
	}

	plan.Spec.TalosConfig.SecretRef.Namespace = "other"
	if _, err := resolveTalosConfig(context.Background(), c, "other", plan); err != nil {
		t.Fatalf("operator namespace should be accepted: %v", err)
	}
}

func TestResolveTalosConfigDefaultsToTalosGeneratedSecret(t *testing.T) {
	const talosconfig = `context: in-cluster
contexts:
  in-cluster:
    endpoints: [10.0.0.1:50000]
    ca: Y2E=
    crt: Y3J0
    key: a2V5
`
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: defaultTalosSecretName, Namespace: "ns", OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "talos.dev/v1alpha1", Kind: "ServiceAccount", Name: defaultTalosSecretName, UID: "u"},
		}},
		Data: map[string][]byte{"config": []byte(talosconfig)},
	}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(secret).Build()
	plan := &patchv1alpha1.PatchPlan{}

	got, err := resolveTalosConfig(context.Background(), c, "ns", plan)
	if err != nil {
		t.Fatal(err)
	}
	if !got.AutoRenewed {
		t.Error("a Secret owned by a talos.dev ServiceAccount should be marked auto-renewed")
	}
	if got.CACert != "Y2E=" || got.ClientCert != "Y3J0" || got.ClientKey != "a2V5" || len(got.Endpoints) != 1 || got.Endpoints[0] != "10.0.0.1:50000" {
		t.Fatalf("unexpected config: %+v", got)
	}

	secret.OwnerReferences = nil
	c = fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(secret).Build()
	plan.Spec.TalosConfig.Endpoints = []string{"10.0.0.2:50000"}
	if got, err = resolveTalosConfig(context.Background(), c, "ns", plan); err != nil || got.Endpoints[0] != "10.0.0.2:50000" || got.AutoRenewed {
		t.Fatalf("plan endpoints should win, got %+v, %v", got, err)
	}
}
