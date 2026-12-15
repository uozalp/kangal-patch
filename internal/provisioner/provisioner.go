// Package provisioner replaces nodes through a node provisioner instead of patching them in place.
package provisioner

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// State is how far the replacement of a released node has come.
type State string

const (
	// Waiting means the provisioner has not started to replace the node.
	Waiting State = "Waiting"
	// Replacing means the provisioner is replacing the node.
	Replacing State = "Replacing"
	// Gone means the node no longer exists.
	Gone State = "Gone"
)

// ErrForeignHold is returned by Unhold for a node held by someone else; such a hold is never removed.
var ErrForeignHold = errors.New("node is held by someone else")

// Provisioner is what the controllers need from a node provisioner. Implementations are
// registered by the key of their PatchPlan provisioner block.
type Provisioner interface {
	// Preflight checks that the managed nodes, and no other node, can be replaced under owner.
	// inPlace are the nodes the plan patches in place.
	Preflight(ctx context.Context, owner string, managed, inPlace []corev1.Node) error
	// Hold keeps nodes from being replaced and reports whether a node changed. Foreign holds are left as they are.
	Hold(ctx context.Context, owner string, nodes []corev1.Node) (changed bool, err error)
	// Unhold removes the holds of owner; a node held by someone else gives ErrForeignHold.
	Unhold(ctx context.Context, owner string, nodes []corev1.Node) error
	// ImageVisible reports whether the provisioner launches the nodes' replacements from imageIDs.
	ImageVisible(ctx context.Context, nodes []corev1.Node, imageIDs []string) (bool, error)
	// State reports the replacement state of a node that had uid.
	State(ctx context.Context, nodeName string, uid types.UID) (State, error)
}
