package controllers

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/constants"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/talos"
)

// openTalos resolves the PatchPlan's Talos config and connects. The returned func closes the client.
func openTalos(ctx context.Context, reader client.Reader, operatorNamespace string, patchPlan *patchv1alpha1.PatchPlan) (*talos.Client, func(), error) {
	talosConfig, err := resolveTalosConfig(ctx, reader, operatorNamespace, patchPlan)
	if err != nil {
		return nil, nil, err
	}

	talosClient, err := talos.NewClient(talosConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Talos client: %w", err)
	}

	return talosClient, func() {
		if cerr := talosClient.Close(); cerr != nil {
			log.FromContext(ctx).Error(cerr, "failed to close Talos client")
		}
	}, nil
}

// defaultTalosSecretName is the Secret Talos generates for the Helm chart's talos.dev ServiceAccount.
const defaultTalosSecretName = "kangal-patch-talos"

// resolveTalosConfig returns the PatchPlan's Talos connection config, loading the certificates
// from the referenced Secret (default: the Talos-generated one), which must live in the operator namespace.
func resolveTalosConfig(ctx context.Context, reader client.Reader, operatorNamespace string, patchPlan *patchv1alpha1.PatchPlan) (*talos.Config, error) {
	talosConfig := &patchPlan.Spec.TalosConfig
	secretRef := talosConfig.SecretRef
	if secretRef == nil {
		secretRef = &patchv1alpha1.SecretReference{Name: defaultTalosSecretName, Namespace: operatorNamespace}
	}
	if secretRef.Namespace == "" {
		return nil, fmt.Errorf("secretRef.namespace must be specified")
	}
	// Rejected before any Get so the error does not reveal whether a foreign Secret exists.
	if secretRef.Namespace != operatorNamespace {
		return nil, fmt.Errorf("secretRef.namespace must be the operator namespace %q", operatorNamespace)
	}

	var secret corev1.Secret
	secretKey := types.NamespacedName{
		Name:      secretRef.Name,
		Namespace: secretRef.Namespace,
	}
	if err := reader.Get(ctx, secretKey, &secret); err != nil {
		return nil, fmt.Errorf("failed to get secret %s/%s: %w", secretRef.Namespace, secretRef.Name, err)
	}

	if raw, ok := secret.Data[constants.TalosconfigFilename]; ok {
		cfg, err := talosConfigFromTalosconfig(raw, talosConfig.Endpoints)
		if err != nil {
			return nil, err
		}
		cfg.AutoRenewed = isTalosServiceAccountSecret(&secret)
		return cfg, nil
	}

	// Validate required keys
	requiredKeys := []string{"ca.crt", "tls.crt", "tls.key"}
	for _, key := range requiredKeys {
		if _, ok := secret.Data[key]; !ok {
			return nil, fmt.Errorf("secret %s/%s missing required key: %s (or a talosconfig under the key %q)", secretRef.Namespace, secretRef.Name, key, constants.TalosconfigFilename)
		}
	}

	return &talos.Config{
		Endpoints:  talosConfig.Endpoints,
		CACert:     string(secret.Data["ca.crt"]),
		ClientCert: string(secret.Data["tls.crt"]),
		ClientKey:  string(secret.Data["tls.key"]),
	}, nil
}

// talosConfigFromTalosconfig reads the current context of a talosconfig, as found in the Secret
// Talos generates for a talos.dev ServiceAccount. The plan's endpoints win over the context's.
func talosConfigFromTalosconfig(raw []byte, endpoints []string) (*talos.Config, error) {
	cfg, err := clientconfig.FromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("failed to parse talosconfig: %w", err)
	}
	ctxCfg, ok := cfg.Contexts[cfg.Context]
	if !ok {
		return nil, fmt.Errorf("talosconfig has no context %q", cfg.Context)
	}
	if len(endpoints) == 0 {
		endpoints = ctxCfg.Endpoints
	}
	return &talos.Config{Endpoints: endpoints, CACert: ctxCfg.CA, ClientCert: ctxCfg.Crt, ClientKey: ctxCfg.Key}, nil
}

// isTalosServiceAccountSecret reports whether the Secret is owned by a talos.dev ServiceAccount,
// whose controller reissues the short-lived certificate before it expires.
func isTalosServiceAccountSecret(secret *corev1.Secret) bool {
	for _, ref := range secret.OwnerReferences {
		if ref.APIVersion == "talos.dev/v1alpha1" && ref.Kind == "ServiceAccount" {
			return true
		}
	}
	return false
}
