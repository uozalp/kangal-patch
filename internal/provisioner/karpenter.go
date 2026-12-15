package provisioner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
)

// Karpenter keys.
const (
	AnnotationDoNotDisrupt = "karpenter.sh/do-not-disrupt"
	LabelNodePool          = "karpenter.sh/nodepool"
	TaintDisrupted         = "karpenter.sh/disrupted"
)

var (
	nodePoolGVK     = schema.GroupVersionKind{Group: "karpenter.sh", Version: "v1", Kind: "NodePool"}
	ec2NodeClassGVK = schema.GroupVersionKind{Group: "karpenter.k8s.aws", Version: "v1", Kind: "EC2NodeClass"}
)

// Karpenter replaces nodes through Karpenter drift. A node is held with karpenter.sh/do-not-disrupt
// and the held-by label naming the owner; NodePools and EC2NodeClasses are read as unstructured.
type Karpenter struct {
	Client client.Client
}

var _ Provisioner = (*Karpenter)(nil)

// +kubebuilder:rbac:groups=karpenter.sh,resources=nodepools,verbs=get;list
// +kubebuilder:rbac:groups=karpenter.k8s.aws,resources=ec2nodeclasses,verbs=get;list

func heldBy(node *corev1.Node) (held bool, owner string) {
	return node.Annotations[AnnotationDoNotDisrupt] == "true", node.Labels[patchv1alpha1.LabelHeldBy]
}

// Preflight fails when a managed node has no NodePool, an in-place node has one, a node outside
// managed shares an EC2NodeClass with them (publishing would drift it uncontrolled) or owner is
// not a valid label value.
func (k *Karpenter) Preflight(ctx context.Context, owner string, managed, inPlace []corev1.Node) error {
	var errs []error
	if msgs := validation.IsValidLabelValue(owner); len(msgs) > 0 {
		errs = append(errs, fmt.Errorf("hold owner %q is not usable as a label value: %s", owner, strings.Join(msgs, "; ")))
	}
	var noPool, pooled []string
	for i := range managed {
		if managed[i].Labels[LabelNodePool] == "" {
			noPool = append(noPool, managed[i].Name)
		}
	}
	for i := range inPlace {
		if inPlace[i].Labels[LabelNodePool] != "" {
			pooled = append(pooled, inPlace[i].Name)
		}
	}
	if len(noPool) > 0 {
		errs = append(errs, fmt.Errorf("node(s) of a karpenter group have no %s label: %s", LabelNodePool, strings.Join(noPool, ", ")))
	}
	if len(pooled) > 0 {
		errs = append(errs, fmt.Errorf("node(s) of an in-place group are managed by Karpenter (%s label): %s", LabelNodePool, strings.Join(pooled, ", ")))
	}
	if len(errs) > 0 || len(managed) == 0 {
		return errors.Join(errs...)
	}

	classes := map[string]bool{}
	for _, pool := range nodePools(managed) {
		class, err := k.nodeClassOf(ctx, pool)
		if err != nil {
			return err
		}
		classes[class] = true
	}
	pools := &unstructured.UnstructuredList{}
	pools.SetGroupVersionKind(nodePoolGVK.GroupVersion().WithKind("NodePoolList"))
	if err := k.Client.List(ctx, pools); err != nil {
		return fmt.Errorf("failed to list NodePools: %w", err)
	}
	var sharing []string
	for i := range pools.Items {
		if classes[nodeClassRef(&pools.Items[i])] {
			sharing = append(sharing, pools.Items[i].GetName())
		}
	}
	req, err := labels.NewRequirement(LabelNodePool, selection.In, sharing)
	if err != nil {
		return err
	}
	var nodes corev1.NodeList
	if err := k.Client.List(ctx, &nodes, client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*req)}); err != nil {
		return fmt.Errorf("failed to list nodes: %w", err)
	}
	var outside []string
	for i := range nodes.Items {
		if !slices.ContainsFunc(managed, func(n corev1.Node) bool { return n.Name == nodes.Items[i].Name }) {
			outside = append(outside, nodes.Items[i].Name)
		}
	}
	if len(outside) > 0 {
		return fmt.Errorf("node(s) %s share an EC2NodeClass with the karpenter groups but are not in one of them; publishing the image would replace them uncontrolled",
			strings.Join(outside, ", "))
	}
	return nil
}

// Hold annotates every node not held yet. A node already held, by owner or anyone else, is left as it is.
func (k *Karpenter) Hold(ctx context.Context, owner string, nodes []corev1.Node) (bool, error) {
	changed := false
	for i := range nodes {
		if held, _ := heldBy(&nodes[i]); held {
			continue
		}
		if err := k.patch(ctx, &nodes[i], func(n *corev1.Node) {
			metaSet(&n.Annotations, AnnotationDoNotDisrupt, "true")
			metaSet(&n.Labels, patchv1alpha1.LabelHeldBy, owner)
		}); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// Unhold removes owner's holds. Nodes held by someone else are left held and reported.
func (k *Karpenter) Unhold(ctx context.Context, owner string, nodes []corev1.Node) error {
	var errs []error
	for i := range nodes {
		held, by := heldBy(&nodes[i])
		switch {
		case by == owner:
			if err := k.patch(ctx, &nodes[i], func(n *corev1.Node) {
				delete(n.Annotations, AnnotationDoNotDisrupt)
				delete(n.Labels, patchv1alpha1.LabelHeldBy)
			}); err != nil {
				return err
			}
		case held:
			errs = append(errs, fmt.Errorf("node %s (%s=%q): %w", nodes[i].Name, patchv1alpha1.LabelHeldBy, by, ErrForeignHold))
		}
	}
	return errors.Join(errs...)
}

// ImageVisible reports whether the EC2NodeClass of every node's NodePool lists all imageIDs.
func (k *Karpenter) ImageVisible(ctx context.Context, nodes []corev1.Node, imageIDs []string) (bool, error) {
	for _, pool := range nodePools(nodes) {
		name, err := k.nodeClassOf(ctx, pool)
		if err != nil {
			return false, err
		}
		class := &unstructured.Unstructured{}
		class.SetGroupVersionKind(ec2NodeClassGVK)
		if err := k.Client.Get(ctx, types.NamespacedName{Name: name}, class); err != nil {
			return false, fmt.Errorf("failed to get EC2NodeClass %s: %w", name, err)
		}
		amis, _, _ := unstructured.NestedSlice(class.Object, "status", "amis")
		var listed []string
		for _, a := range amis {
			if m, ok := a.(map[string]any); ok {
				id, _ := m["id"].(string)
				listed = append(listed, id)
			}
		}
		for _, id := range imageIDs {
			if !slices.Contains(listed, id) {
				return false, nil
			}
		}
	}
	return true, nil
}

// State is Gone when the node is missing or was recreated, Replacing while Karpenter disrupts it.
func (k *Karpenter) State(ctx context.Context, nodeName string, uid types.UID) (State, error) {
	var node corev1.Node
	if err := k.Client.Get(ctx, types.NamespacedName{Name: nodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return Gone, nil
		}
		return "", err
	}
	if uid != "" && node.UID != uid {
		return Gone, nil
	}
	if slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == TaintDisrupted }) {
		return Replacing, nil
	}
	return Waiting, nil
}

func (k *Karpenter) nodeClassOf(ctx context.Context, pool string) (string, error) {
	np := &unstructured.Unstructured{}
	np.SetGroupVersionKind(nodePoolGVK)
	if err := k.Client.Get(ctx, types.NamespacedName{Name: pool}, np); err != nil {
		return "", fmt.Errorf("failed to get NodePool %s: %w", pool, err)
	}
	class := nodeClassRef(np)
	if class == "" {
		return "", fmt.Errorf("NodePool %s has no spec.template.spec.nodeClassRef.name", pool)
	}
	return class, nil
}

func nodeClassRef(np *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(np.Object, "spec", "template", "spec", "nodeClassRef", "name")
	return name
}

// nodePools returns the distinct NodePools of nodes, sorted.
func nodePools(nodes []corev1.Node) []string {
	var pools []string
	for i := range nodes {
		if p := nodes[i].Labels[LabelNodePool]; p != "" && !slices.Contains(pools, p) {
			pools = append(pools, p)
		}
	}
	slices.Sort(pools)
	return pools
}

func (k *Karpenter) patch(ctx context.Context, node *corev1.Node, mutate func(*corev1.Node)) error {
	modified := node.DeepCopy()
	mutate(modified)
	if err := k.Client.Patch(ctx, modified, client.MergeFrom(node)); err != nil {
		return fmt.Errorf("failed to patch node %s: %w", node.Name, err)
	}
	*node = *modified
	return nil
}

func metaSet(m *map[string]string, key, value string) {
	if *m == nil {
		*m = map[string]string{}
	}
	(*m)[key] = value
}
