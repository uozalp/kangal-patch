package talos

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// callTimeout bounds every Talos API call so a hung node cannot block a reconcile worker.
const callTimeout = 30 * time.Second

// Client wraps Talos API client operations
type Client struct {
	client *client.Client
}

// nodeCtx targets a single node directly (unlike deprecated WithNodes, which proxies via apid)
// and applies callTimeout.
func nodeCtx(ctx context.Context, nodeName string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	return client.WithNode(ctx, nodeName), cancel
}

// Config holds Talos API connection details; the certificates are PEM, raw or base64-encoded.
type Config struct {
	Endpoints  []string
	CACert     string
	ClientCert string
	ClientKey  string

	// AutoRenewed marks credentials that Talos reissues before they expire.
	AutoRenewed bool
}

// ClientCertExpiry returns the NotAfter time of the first client certificate.
func (c *Config) ClientCertExpiry() (time.Time, error) {
	data, err := decodePEM(c.ClientCert)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to decode client cert: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return time.Time{}, errors.New("client cert contains no PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to parse client cert: %w", err)
	}
	return cert.NotAfter, nil
}

// PermissionDenied reports whether err is a Talos API authorization failure, meaning the
// credentials are valid but their role does not allow the call.
func PermissionDenied(err error) bool {
	return status.Code(err) == codes.PermissionDenied
}

// NewClient creates a new Talos client
func NewClient(config *Config) (*Client, error) {
	if config == nil {
		return nil, fmt.Errorf("config is nil")
	}

	if len(config.Endpoints) == 0 {
		return nil, fmt.Errorf("no Talos endpoints provided")
	}

	tlsConfig, err := createTLSConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create TLS config: %w", err)
	}

	opts := []client.OptionFunc{
		client.WithEndpoints(config.Endpoints...),
		client.WithTLSConfig(tlsConfig),
	}

	talosClient, err := client.New(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create Talos client: %w", err)
	}

	return &Client{client: talosClient}, nil
}

// GetVersion retrieves the Talos version from a node
func (c *Client) GetVersion(ctx context.Context, nodeName string) (string, error) {
	ctx, cancel := nodeCtx(ctx, nodeName)
	defer cancel()

	resp, err := c.client.Version(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get version from node %s: %w", nodeName, err)
	}

	for _, msg := range resp.Messages {
		if msg.Version != nil && msg.Version.Tag != "" {
			return msg.Version.Tag, nil
		}
	}

	return "", fmt.Errorf("no version response received from node %s", nodeName)
}

// CheckConnection verifies the configured endpoints are reachable and accept the client
// credentials, without targeting a specific node.
func (c *Client) CheckConnection(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	if _, err := c.client.Version(ctx); err != nil {
		return fmt.Errorf("failed to query Talos endpoint: %w", err)
	}

	return nil
}

// CheckAdminRole reports a PermissionDenied error when the credentials may not apply machine config,
// which also covers the Talos upgrade call (both need os:admin). It sends an empty dry-run request,
// so nothing is applied; any other outcome, including the config being rejected, means the role is fine.
func (c *Client) CheckAdminRole(ctx context.Context, nodeName string) error {
	ctx, cancel := nodeCtx(ctx, nodeName)
	defer cancel()

	_, err := c.client.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Mode:   machineapi.ApplyConfigurationRequest_NO_REBOOT,
		DryRun: true,
	})
	if PermissionDenied(err) {
		return fmt.Errorf("node %s: %w", nodeName, err)
	}
	return nil
}

// GetSchematicID returns the factory schematic ID the node is currently running, or an empty
// string if the node was not installed from a factory image.
func (c *Client) GetSchematicID(ctx context.Context, nodeName string) (string, error) {
	ctx, cancel := nodeCtx(ctx, nodeName)
	defer cancel()

	items, err := c.client.State().List(ctx, resource.NewMetadata(runtimeres.NamespaceName, runtimeres.ExtensionStatusType, "", resource.VersionUndefined))
	if err != nil {
		return "", fmt.Errorf("failed to list extensions on node %s: %w", nodeName, err)
	}

	// Talos reports the schematic as a pseudo-extension named "schematic" whose version is the ID.
	for _, item := range items.Items {
		ext, ok := item.(*runtimeres.ExtensionStatus)
		if !ok {
			continue
		}
		if spec := ext.TypedSpec(); spec.Metadata.Name == "schematic" {
			return spec.Metadata.Version, nil
		}
	}

	return "", nil
}

// GetInstaller returns the platform the node runs on and whether it booted with secure boot,
// which together name its installer image.
func (c *Client) GetInstaller(ctx context.Context, nodeName string) (string, bool, error) {
	ctx, cancel := nodeCtx(ctx, nodeName)
	defer cancel()

	res, err := c.client.State().Get(ctx, resource.NewMetadata(runtimeres.NamespaceName, runtimeres.PlatformMetadataType, runtimeres.PlatformMetadataID, resource.VersionUndefined))
	if err != nil {
		return "", false, fmt.Errorf("failed to get platform of node %s: %w", nodeName, err)
	}
	platform, ok := res.(*runtimeres.PlatformMetadata)
	if !ok {
		return "", false, fmt.Errorf("unexpected resource type for platform on node %s", nodeName)
	}

	res, err = c.client.State().Get(ctx, resource.NewMetadata(runtimeres.NamespaceName, runtimeres.SecurityStateType, runtimeres.SecurityStateID, resource.VersionUndefined))
	if err != nil {
		return "", false, fmt.Errorf("failed to get security state of node %s: %w", nodeName, err)
	}
	security, ok := res.(*runtimeres.SecurityState)
	if !ok {
		return "", false, fmt.Errorf("unexpected resource type for security state on node %s", nodeName)
	}

	return platform.TypedSpec().Platform, security.TypedSpec().SecureBoot, nil
}

// Upgrade initiates an OS upgrade on a node
func (c *Client) Upgrade(ctx context.Context, nodeName, image string) error {
	ctx, cancel := nodeCtx(ctx, nodeName)
	defer cancel()

	// TODO: migrate to LifecycleClient's streaming Upgrade RPC once adopted across the codebase
	//nolint:staticcheck // SA1019: UpgradeWithOptions deprecated in favor of LifecycleClient
	resp, err := c.client.UpgradeWithOptions(
		ctx,
		client.WithUpgradeImage(image),
		client.WithUpgradePreserve(true),
		client.WithUpgradeStage(false),
		client.WithUpgradeForce(false),
	)
	if err != nil {
		return fmt.Errorf("upgrade failed for node %s: %w", nodeName, err)
	}

	if len(resp.Messages) == 0 {
		return fmt.Errorf("no response received from node %s", nodeName)
	}

	return nil
}

// PatchKubeletVersion patches the kubelet image on a node via a machine config patch. Unlike
// Upgrade, this does not reboot the node - Talos restarts the kubelet service in place.
func (c *Client) PatchKubeletVersion(ctx context.Context, nodeName, kubeletImage string) error {
	return c.patchMachineConfig(ctx, nodeName, kubeletPatch(kubeletImage))
}

func kubeletPatch(kubeletImage string) string {
	return fmt.Sprintf("machine:\n  kubelet:\n    image: %q\n", kubeletImage)
}

// PatchControlPlaneVersion patches the kube-apiserver, kube-controller-manager and kube-scheduler
// static pod images on a control plane node via a machine config patch. Does not reboot the node -
// Talos restarts the static pods in place.
func (c *Client) PatchControlPlaneVersion(ctx context.Context, nodeName, apiServerImage, controllerManagerImage, schedulerImage string) error {
	return c.patchMachineConfig(ctx, nodeName, controlPlanePatch(apiServerImage, controllerManagerImage, schedulerImage))
}

func controlPlanePatch(apiServerImage, controllerManagerImage, schedulerImage string) string {
	return fmt.Sprintf("cluster:\n  apiServer:\n    image: %q\n  controllerManager:\n    image: %q\n  scheduler:\n    image: %q\n",
		apiServerImage, controllerManagerImage, schedulerImage)
}

// patchMachineConfig applies a strategic merge patch to a node's machine config without a reboot.
// Strategic merge (unlike JSON6902) also works on multi-document machine configs.
func (c *Client) patchMachineConfig(ctx context.Context, nodeName, patch string) error {
	ctx, cancel := nodeCtx(ctx, nodeName)
	defer cancel()

	res, err := c.client.State().Get(ctx, resource.NewMetadata(configres.NamespaceName, configres.MachineConfigType, configres.ActiveID, resource.VersionUndefined))
	if err != nil {
		return fmt.Errorf("failed to get machine config from node %s: %w", nodeName, err)
	}

	mc, ok := res.(*configres.MachineConfig)
	if !ok {
		return fmt.Errorf("unexpected resource type for machine config on node %s", nodeName)
	}

	currentBytes, err := mc.Provider().Bytes()
	if err != nil {
		return fmt.Errorf("failed to read machine config from node %s: %w", nodeName, err)
	}

	patches, err := configpatcher.LoadPatches([]string{patch})
	if err != nil {
		return fmt.Errorf("failed to load config patch: %w", err)
	}

	out, err := configpatcher.Apply(configpatcher.WithBytes(currentBytes), patches)
	if err != nil {
		return fmt.Errorf("failed to apply config patch: %w", err)
	}

	patchedBytes, err := out.Bytes()
	if err != nil {
		return fmt.Errorf("failed to encode patched machine config: %w", err)
	}

	if _, err := c.client.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data: patchedBytes,
		Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT,
	}); err != nil {
		return fmt.Errorf("failed to apply machine config to node %s: %w", nodeName, err)
	}

	return nil
}

// MachineUnready returns why Talos does not report the node running and ready, or "" when it does.
func (c *Client) MachineUnready(ctx context.Context, nodeName string) (string, error) {
	ctx, cancel := nodeCtx(ctx, nodeName)
	defer cancel()

	res, err := c.client.State().Get(ctx, resource.NewMetadata(runtimeres.NamespaceName, runtimeres.MachineStatusType, runtimeres.MachineStatusID, resource.VersionUndefined))
	if err != nil {
		return "", fmt.Errorf("failed to get machine status from node %s: %w", nodeName, err)
	}
	ms, ok := res.(*runtimeres.MachineStatus)
	if !ok {
		return "", fmt.Errorf("unexpected resource type for machine status on node %s", nodeName)
	}

	spec := ms.TypedSpec()
	if spec.Stage != runtimeres.MachineStageRunning {
		return fmt.Sprintf("Talos machine stage is %s", spec.Stage), nil
	}
	if !spec.Status.Ready {
		unmet := make([]string, len(spec.Status.UnmetConditions))
		for i, u := range spec.Status.UnmetConditions {
			unmet[i] = u.Name + ": " + u.Reason
		}
		return "Talos machine not ready: " + strings.Join(unmet, ", "), nil
	}
	return "", nil
}

// EtcdUnhealthy returns why etcd is not healthy, or "" when it is: every control plane node reports
// a leader, no errors and is not a learner, and the member list holds exactly one voting member per
// control plane node. A node that does not answer counts as unhealthy, not as an error.
func (c *Client) EtcdUnhealthy(ctx context.Context, controlPlaneNodes []string) (string, error) {
	if len(controlPlaneNodes) == 0 {
		return "", nil
	}

	for _, node := range controlPlaneNodes {
		nctx, cancel := nodeCtx(ctx, node)
		resp, err := c.client.EtcdStatus(nctx)
		cancel()
		if err != nil {
			return fmt.Sprintf("etcd status on %s: %v", node, err), nil
		}
		if len(resp.Messages) == 0 || resp.Messages[0].MemberStatus == nil {
			return "etcd status on " + node + ": empty response", nil
		}
		if why := etcdMemberProblem(node, resp.Messages[0].MemberStatus); why != "" {
			return why, nil
		}
	}

	nctx, cancel := nodeCtx(ctx, controlPlaneNodes[0])
	defer cancel()
	resp, err := c.client.EtcdMemberList(nctx, &machineapi.EtcdMemberListRequest{})
	if err != nil {
		return fmt.Sprintf("etcd member list: %v", err), nil
	}
	if len(resp.Messages) == 0 {
		return "etcd member list: empty response", nil
	}
	return etcdMembersProblem(resp.Messages[0].Members, len(controlPlaneNodes)), nil
}

// etcdMemberProblem returns why one node's etcd status is unhealthy, or "" when it is fine.
func etcdMemberProblem(node string, st *machineapi.EtcdMemberStatus) string {
	switch {
	case len(st.Errors) > 0:
		return fmt.Sprintf("etcd on %s reports errors: %s", node, strings.Join(st.Errors, "; "))
	case st.IsLearner:
		return "etcd on " + node + " is still a learner"
	case st.Leader == 0:
		return "etcd on " + node + " sees no leader"
	}
	return ""
}

// etcdMembersProblem returns why the member list is unhealthy, or "" when it holds exactly one
// voting member per control plane node.
func etcdMembersProblem(members []*machineapi.EtcdMember, controlPlaneNodes int) string {
	for _, m := range members {
		if m.IsLearner {
			return "etcd member " + m.Hostname + " is still a learner"
		}
	}
	if len(members) != controlPlaneNodes {
		return fmt.Sprintf("etcd has %d voting member(s), want one per control plane node (%d)", len(members), controlPlaneNodes)
	}
	return ""
}

// ErrImageAPIUnsupported is returned by PullImage when the node's Talos has no image service API
// (Talos older than 1.13).
var ErrImageAPIUnsupported = errors.New("node has no Talos image pull API (Talos older than 1.13)")

// PullImage pulls image into the node's system containerd namespace, where the Talos upgrade looks
// for its installer image. The pull is aborted when no progress arrives for stall; ctx bounds the
// whole pull.
func (c *Client) PullImage(ctx context.Context, nodeName, image string, stall time.Duration) error {
	ctx, cancel := context.WithCancelCause(client.WithNode(ctx, nodeName))
	defer cancel(nil)
	stalled := fmt.Errorf("no pull progress for %s", stall)
	timer := time.AfterFunc(stall, func() { cancel(stalled) })
	defer timer.Stop()

	stream, err := c.client.ImageService().Pull(ctx, &machineapi.ImageServicePullRequest{
		Containerd: &common.ContainerdInstance{Driver: common.ContainerDriver_CONTAINERD, Namespace: common.ContainerdNamespace_NS_SYSTEM},
		ImageRef:   image,
	})
	for err == nil {
		_, err = stream.Recv()
		timer.Reset(stall)
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	if status.Code(err) == codes.Unimplemented {
		return ErrImageAPIUnsupported
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	return fmt.Errorf("failed to pull %s on node %s: %w", image, nodeName, err)
}

// EtcdSnapshot streams a snapshot of the etcd member on nodeName. It needs the os:etcd:backup (or
// os:admin) role. The stream has no call timeout of its own: cancel ctx to abort it, and read the
// whole stream before trusting it, as a mid-stream failure surfaces as a read error.
func (c *Client) EtcdSnapshot(ctx context.Context, nodeName string) (io.ReadCloser, error) {
	stream, err := c.client.EtcdSnapshot(client.WithNode(ctx, nodeName), &machineapi.EtcdSnapshotRequest{})
	if err != nil {
		return nil, fmt.Errorf("failed to start etcd snapshot on node %s: %w", nodeName, err)
	}
	return stream, nil
}

// Close closes the Talos client connection
func (c *Client) Close() error {
	if c.client != nil {
		return c.client.Close()
	}
	return nil
}

// decodePEM accepts raw PEM (kubectl --from-file) or base64-encoded PEM.
func decodePEM(s string) ([]byte, error) {
	if strings.HasPrefix(strings.TrimSpace(s), "-----BEGIN") {
		return []byte(s), nil
	}
	return base64.StdEncoding.DecodeString(s)
}

// createTLSConfig creates a TLS configuration from the Talos config
func createTLSConfig(config *Config) (*tls.Config, error) {
	caCertData, err := decodePEM(config.CACert)
	if err != nil {
		return nil, fmt.Errorf("failed to decode CA cert from base64: %w", err)
	}

	caCertPool := x509.NewCertPool()
	if !caCertPool.AppendCertsFromPEM(caCertData) {
		return nil, fmt.Errorf("failed to append CA cert to pool")
	}

	clientCertData, err := decodePEM(config.ClientCert)
	if err != nil {
		return nil, fmt.Errorf("failed to decode client cert from base64: %w", err)
	}

	clientKeyData, err := decodePEM(config.ClientKey)
	if err != nil {
		return nil, fmt.Errorf("failed to decode client key from base64: %w", err)
	}

	clientCert, err := tls.X509KeyPair(clientCertData, clientKeyData)
	if err != nil {
		return nil, fmt.Errorf("failed to load client cert/key: %w", err)
	}

	return &tls.Config{
		RootCAs:      caCertPool,
		Certificates: []tls.Certificate{clientCert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}
