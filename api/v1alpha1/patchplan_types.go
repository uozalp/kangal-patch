package v1alpha1

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// AutoUpdateSpec turns a PatchPlan into a template: instead of patching nodes itself, the plan
// watches for new Talos releases and creates a child PatchPlan with talosVersion set for each one.
type AutoUpdateSpec struct {
	// Enabled turns the PatchPlan into an auto-update template.
	Enabled bool `json:"enabled"`

	// Allow is the largest version change applied automatically, relative to the lowest Talos version
	// running on the selected nodes. "patch" only moves within the current minor (1.14.x -> 1.14.y);
	// "minor" also allows stepping to the next minor (1.13.x -> 1.14.x), never skipping one.
	// +kubebuilder:validation:Enum=patch;minor
	// +kubebuilder:default=patch
	// +optional
	Allow string `json:"allow,omitempty"`

	// CheckInterval is how often to look for a new release (minimum 1m).
	// +kubebuilder:default="1h"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	CheckInterval metav1.Duration `json:"checkInterval,omitempty"`

	// MinReleaseAge is how old a release must be before it is used, so a release that is pulled or
	// hot-fixed right after publication is never rolled out.
	// +kubebuilder:default="0s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	MinReleaseAge metav1.Duration `json:"minReleaseAge,omitempty"`

	// Approval requires a person to approve each release before its child PatchPlan is created.
	// +optional
	Approval *ApprovalSpec `json:"approval,omitempty"`

	// Promotion shares rollout results between clusters through an OCI registry, so a downstream
	// cluster only takes releases an upstream cluster has completed.
	// +optional
	Promotion *PromotionSpec `json:"promotion,omitempty"`
}

// PromotionSpec configures the promotion gate. Clusters cannot see each other; the upstream cluster
// publishes a small record per completed version to an OCI repository and the downstream cluster reads it.
type PromotionSpec struct {
	// Publish records every version this plan rolls out to all nodes without failures.
	// +optional
	Publish *PromotionPublish `json:"publish,omitempty"`

	// WaitFor holds back a release until every listed stage has completed it.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	WaitFor []PromotionSource `json:"waitFor,omitempty"`
}

// PromotionPublish names where this cluster publishes its completed versions.
type PromotionPublish struct {
	// Stage names this cluster in the chain, for example "test". It becomes part of the tag.
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	// +kubebuilder:validation:MaxLength=63
	Stage string `json:"stage"`

	// OCI is the repository records are pushed to, for example ghcr.io/acme/kangal-promotions.
	// +kubebuilder:validation:MinLength=1
	OCI string `json:"oci"`

	// SecretRef references a kubernetes.io/dockerconfigjson Secret in the operator namespace with push
	// rights. If omitted, ambient credentials are used.
	// +optional
	SecretRef *SecretReference `json:"secretRef,omitempty"`
}

// PromotionSource names an upstream stage a release must have completed.
type PromotionSource struct {
	// Stage is the upstream stage, as set in its publish.stage.
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	// +kubebuilder:validation:MaxLength=63
	Stage string `json:"stage"`

	// OCI is the repository the upstream cluster publishes to.
	// +kubebuilder:validation:MinLength=1
	OCI string `json:"oci"`

	// Soak is how long a version must have been completed upstream before it is used here.
	// +kubebuilder:default="0s"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	Soak metav1.Duration `json:"soak,omitempty"`

	// SecretRef references a kubernetes.io/dockerconfigjson Secret in the operator namespace with pull
	// rights. If omitted, ambient credentials and anonymous access are used.
	// +optional
	SecretRef *SecretReference `json:"secretRef,omitempty"`
}

// PromotionStatus reports the promotion gate of an auto-update template.
type PromotionStatus struct {
	// Published lists the versions recorded in the publish repository.
	// +optional
	Published []string `json:"published,omitempty"`

	// PublishError is the last error publishing a record; it is retried every 5 minutes.
	// +optional
	PublishError string `json:"publishError,omitempty"`

	// PublishFailedAt is when the last publish attempt failed. It is empty while PublishError is.
	// +optional
	PublishFailedAt *metav1.Time `json:"publishFailedAt,omitempty"`

	// Problems lists the promotion repositories that could not be reached or refused the credentials.
	// +optional
	Problems []string `json:"problems,omitempty"`

	// HeldBack explains why each newer release is not rolled out yet.
	// +optional
	HeldBack []string `json:"heldBack,omitempty"`

	// OverrideIgnored explains an override annotation that did not name an eligible release.
	// +optional
	OverrideIgnored string `json:"overrideIgnored,omitempty"`
}

// ApprovalSpec configures how releases are approved. The channel, approvers and the number of
// approvals needed are operator-wide settings, not part of the plan.
type ApprovalSpec struct {
	// Slack announces each eligible release in Slack, where authorized users approve or reject it.
	// +optional
	Slack *SlackApprovalSpec `json:"slack,omitempty"`
}

// SlackApprovalSpec enables approval through Slack.
type SlackApprovalSpec struct {
	// Enabled turns on Slack approval for this plan.
	Enabled bool `json:"enabled"`

	// ExpireAfter is how long a release may wait for a decision. An expired release is treated like a
	// rejected one. Omitted means a pending approval never expires.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	ExpireAfter *metav1.Duration `json:"expireAfter,omitempty"`
}

// ApprovalState is the state of a release approval.
// +kubebuilder:validation:Enum=Pending;Approved;Rejected;Superseded;Expired;Cancelled
type ApprovalState string

const (
	ApprovalPending    ApprovalState = "Pending"
	ApprovalApproved   ApprovalState = "Approved"
	ApprovalRejected   ApprovalState = "Rejected"
	ApprovalSuperseded ApprovalState = "Superseded"
	ApprovalExpired    ApprovalState = "Expired"
	ApprovalCancelled  ApprovalState = "Cancelled"
)

// ApprovalVote is a decision of one Slack user.
type ApprovalVote struct {
	UserID string      `json:"userID"`
	Time   metav1.Time `json:"time"`
}

// SlackMessageRef locates the Slack message that announces a release.
type SlackMessageRef struct {
	ChannelID string `json:"channelID"`
	// MessageTS is empty until the message has been posted.
	// +optional
	MessageTS string `json:"messageTS,omitempty"`
}

// ApprovalRecord is the approval of one release.
type ApprovalRecord struct {
	// ID is derived from the plan UID and the version, so announcing is idempotent.
	ID      string `json:"id"`
	Version string `json:"version"`

	// PreviousVersion is the lowest Talos version on the nodes when the release was announced.
	// +optional
	PreviousVersion string `json:"previousVersion,omitempty"`

	State ApprovalState `json:"state"`

	// PromotionNote is the promotion gate evidence shown with the release, for example
	// "completed in test 3 days ago", or that the gate was overridden.
	// +optional
	PromotionNote string `json:"promotionNote,omitempty"`

	// RequiredApprovals is the number of approvals needed, fixed when the release was announced.
	RequiredApprovals int32 `json:"requiredApprovals"`

	// +optional
	Approvals []ApprovalVote `json:"approvals,omitempty"`
	// +optional
	Rejections []ApprovalVote `json:"rejections,omitempty"`

	// +optional
	Slack *SlackMessageRef `json:"slack,omitempty"`

	AnnouncedAt metav1.Time `json:"announcedAt"`

	// ExpiresAt is set only when expireAfter is configured.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// Applied is set once the child PatchPlan of an approved release has been created.
	// +optional
	Applied bool `json:"applied,omitempty"`

	// RenderedState identifies what the Slack message currently shows.
	// +optional
	RenderedState string `json:"renderedState,omitempty"`
}

// ApprovalStatus reports the release approvals of an auto-update template.
type ApprovalStatus struct {
	// Current is the approval that is awaiting a decision or Slack synchronization.
	// +optional
	Current *ApprovalRecord `json:"current,omitempty"`

	// History holds the latest resolved approvals, newest first (at most 10).
	// +kubebuilder:validation:MaxItems=10
	// +optional
	History []ApprovalRecord `json:"history,omitempty"`
}

// AutoUpdateStatus reports the state of the release watcher of an auto-update template.
type AutoUpdateStatus struct {
	// LastCheckTime is when the releases were last evaluated.
	// +optional
	LastCheckTime *metav1.Time `json:"lastCheckTime,omitempty"`

	// CurrentVersion is the lowest Talos version found on the selected nodes.
	// +optional
	CurrentVersion string `json:"currentVersion,omitempty"`

	// LatestVersion is the newest stable upstream release, regardless of age or the allow setting.
	// +optional
	LatestVersion string `json:"latestVersion,omitempty"`

	// PendingVersion is a newer release that is still younger than minReleaseAge.
	// +optional
	PendingVersion string `json:"pendingVersion,omitempty"`

	// LastCreatedPlan is the name of the most recent child PatchPlan.
	// +optional
	LastCreatedPlan string `json:"lastCreatedPlan,omitempty"`

	// Approval is the state of the release approvals.
	// +optional
	Approval *ApprovalStatus `json:"approval,omitempty"`

	// Promotion is the state of the promotion gate.
	// +optional
	Promotion *PromotionStatus `json:"promotion,omitempty"`
}

// TargetSpec defines the target Talos and/or Kubernetes version specification.
// At least one of TalosVersion, KubernetesVersion or an enabled AutoUpdate must be set.
// TalosVersion and KubernetesVersion are immutable once set; roll out a new version with a new PatchPlan.
// +kubebuilder:validation:XValidation:rule="has(self.talosVersion) ? (has(oldSelf.talosVersion) && self.talosVersion == oldSelf.talosVersion) : !has(oldSelf.talosVersion)",message="target.talosVersion is immutable; create a new PatchPlan for a new version"
// +kubebuilder:validation:XValidation:rule="has(self.kubernetesVersion) ? (has(oldSelf.kubernetesVersion) && self.kubernetesVersion == oldSelf.kubernetesVersion) : !has(oldSelf.kubernetesVersion)",message="target.kubernetesVersion is immutable; create a new PatchPlan for a new version"
type TargetSpec struct {
	// AutoUpdate makes this PatchPlan a template that creates a child PatchPlan per Talos release.
	// TalosVersion and KubernetesVersion must be omitted when it is enabled.
	// +optional
	AutoUpdate *AutoUpdateSpec `json:"autoUpdate,omitempty"`

	// TalosVersion is the desired Talos OS version (e.g., v1.14.8). Omit to leave the Talos
	// version untouched and only upgrade KubernetesVersion.
	// +kubebuilder:validation:Pattern=`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`
	// +optional
	TalosVersion string `json:"talosVersion,omitempty"`

	// KubernetesVersion is the desired Kubernetes version (e.g., v1.32.4). Omit to leave the
	// Kubernetes version untouched and only upgrade TalosVersion.
	// Preflight requires strategy.order to schedule every control plane node before any worker
	// node, since kubelets must never run newer than the control plane they connect to.
	// +kubebuilder:validation:Pattern=`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`

	// AllowTalosDowngrade permits a talosVersion older than a node's running version, e.g. to roll back a
	// broken release. Without it such a plan fails preflight. Kubernetes downgrades are never allowed.
	// +optional
	AllowTalosDowngrade bool `json:"allowTalosDowngrade,omitempty"`

	// Source specifies the image source: "factory" (default) or "ghcr" (legacy, Talos < 1.14)
	// +kubebuilder:validation:Enum=factory;ghcr
	// +kubebuilder:default=factory
	Source string `json:"source,omitempty"`

	// Installer specifies the installer type (e.g., "aws", "azure", "nocloud")
	// When source=factory and this is omitted, each node's own platform is used.
	// +kubebuilder:validation:Pattern=`^[a-z0-9-]+$`
	// +optional
	Installer string `json:"installer,omitempty"`

	// SchematicID is the Talos factory schematic ID.
	// When source=factory and this is omitted, each node keeps the schematic it is currently running.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	// +optional
	SchematicID string `json:"schematicID,omitempty"`

	// SecureBoot enables secure boot for the installer image
	// Only applicable when source=factory. When omitted, each node keeps the secure boot state it booted with.
	// +optional
	SecureBoot *bool `json:"secureBoot,omitempty"`
}

// UsesFactory reports whether the installer image comes from Image Factory; an empty source does.
func (t TargetSpec) UsesFactory() bool {
	return t.Source != "ghcr"
}

// PatchPlanSpec defines the desired state of PatchPlan
// +kubebuilder:validation:XValidation:rule="has(self.target.talosVersion) || has(self.target.kubernetesVersion) || (has(self.target.autoUpdate) && self.target.autoUpdate.enabled)",message="at least one of target.talosVersion, target.kubernetesVersion or an enabled target.autoUpdate must be set"
// +kubebuilder:validation:XValidation:rule="!(has(self.target.autoUpdate) && self.target.autoUpdate.enabled) || (!has(self.target.talosVersion) && !has(self.target.kubernetesVersion))",message="target.talosVersion and target.kubernetesVersion must be omitted when target.autoUpdate is enabled"
// +kubebuilder:validation:XValidation:rule="!(has(self.target.autoUpdate) && self.target.autoUpdate.enabled) || !has(self.target.allowTalosDowngrade) || !self.target.allowTalosDowngrade",message="target.allowTalosDowngrade is not allowed on an auto-update template"
type PatchPlanSpec struct {
	// Target defines the target Talos and/or Kubernetes version specification
	// +kubebuilder:validation:Required
	Target TargetSpec `json:"target"`

	// NodeSelector selects the complete population of nodes this plan may patch. Groups only
	// filter this population and never add nodes. An empty selector selects every node.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// Groups defines custom node groups by name. A group is a label filter over the nodes picked by
	// nodeSelector and may overlap with other groups; strategy.order decides which group schedules
	// a node matching several. The built-in groups "workers" and "controlPlane" need not be
	// declared; declaring them only sets their concurrency.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Groups map[string]GroupSpec `json:"groups,omitempty"`

	// Strategy defines the order in which groups are rolled out.
	// +kubebuilder:default={}
	Strategy StrategySpec `json:"strategy,omitempty"`

	// FailurePolicy defines what happens when a node fails to patch.
	// +kubebuilder:default={}
	FailurePolicy FailurePolicySpec `json:"failurePolicy,omitempty"`

	// Retention defines how long finished rollout history is kept.
	// +kubebuilder:default={}
	Retention RetentionSpec `json:"retention,omitempty"`

	// DelayBetweenNodes is the delay between patching individual nodes (e.g., "30s", "2m")
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	DelayBetweenNodes metav1.Duration `json:"delayBetweenNodes,omitempty"`

	// RespectPDBs indicates whether to respect PodDisruptionBudgets during node drain
	// +kubebuilder:default=true
	// +optional
	RespectPDBs bool `json:"respectPDBs"`

	// EvictUnmanagedPods allows the drain to evict pods that have no controller (bare pods). They are
	// deleted for good; without this the drain refuses and the PatchJob fails.
	// +kubebuilder:default=false
	EvictUnmanagedPods bool `json:"evictUnmanagedPods,omitempty"`

	// DrainTimeout is the maximum time to wait for node drain
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	DrainTimeout metav1.Duration `json:"drainTimeout,omitempty"`

	// RebootTimeout is the maximum time to wait for node to reboot and become ready
	// +kubebuilder:default="10m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	RebootTimeout metav1.Duration `json:"rebootTimeout,omitempty"`

	// KubernetesUpgradeTimeout is the maximum time to wait for the kubelet and control plane static
	// pods to report the target Kubernetes version
	// +kubebuilder:default="10m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	KubernetesUpgradeTimeout metav1.Duration `json:"kubernetesUpgradeTimeout,omitempty"`

	// Paused pauses the patching operation
	// +kubebuilder:default=false
	Paused bool `json:"paused,omitempty"`

	// Cancelled permanently stops the patching operation. Unlike Paused, scheduling of new
	// nodes stops for good and the plan moves to the terminal Cancelled phase. PatchJobs
	// already in progress are not affected and run to completion.
	// +kubebuilder:default=false
	Cancelled bool `json:"cancelled,omitempty"`

	// TalosConfig contains Talos API connection information
	// +optional
	TalosConfig TalosConfig `json:"talosConfig,omitempty"`

	// Maintenance defines maintenance windows for patching operations
	// +optional
	Maintenance *MaintenanceSpec `json:"maintenance,omitempty"`

	// HealthChecks gate every scheduling round: no new node is started until all of them pass.
	// Groups may add checks of their own under groups.<name>.healthChecks.
	// +listType=map
	// +listMapKey=description
	// +kubebuilder:validation:MaxItems=32
	// +optional
	HealthChecks []HealthCheck `json:"healthChecks,omitempty"`

	// HealthGate configures the built-in health checks every node must pass before it is drained
	// and after it rebooted. Groups may override it field by field.
	// +optional
	HealthGate *HealthGateSpec `json:"healthGate,omitempty"`

	// VolumeDetach holds a drained node until its VolumeAttachments are gone before it is upgraded.
	// Groups may override it field by field.
	// +optional
	VolumeDetach *VolumeDetachSpec `json:"volumeDetach,omitempty"`

	// PrePull pulls the installer image onto each node before it is cordoned.
	// +optional
	PrePull *PrePullSpec `json:"prePull,omitempty"`

	// EtcdSnapshot takes an etcd snapshot and uploads it to S3-compatible storage before a control
	// plane node is upgraded. No control plane node is touched without a fresh snapshot.
	// +optional
	EtcdSnapshot *EtcdSnapshotSpec `json:"etcdSnapshot,omitempty"`

	// Hooks are Jobs run before the first node is touched and after the plan finished, and before
	// and after every node. Groups may declare hooks of their own that run around that group and
	// its nodes.
	// +optional
	Hooks *HooksSpec `json:"hooks,omitempty"`

	// Provisioner holds plan-wide defaults for groups whose nodes are replaced by a provisioner
	// instead of being patched in place. It marks no group by itself.
	// +optional
	Provisioner *ProvisionerSpec `json:"provisioner,omitempty"`
}

// ProvisionerKarpenter is the key of the Karpenter provisioner.
const ProvisionerKarpenter = "karpenter"

// DefaultReplaceTimeout is how long a released node may take to be replaced when unset.
const DefaultReplaceTimeout = 45 * time.Minute

// ProvisionerSpec selects the provisioner that replaces a group's nodes. Exactly one key must be set.
type ProvisionerSpec struct {
	// Karpenter replaces the nodes through Karpenter drift: Kangal publishes a new image, holds every
	// node with karpenter.sh/do-not-disrupt and releases them one by one.
	// +optional
	Karpenter *KarpenterSpec `json:"karpenter,omitempty"`
}

// KarpenterSpec configures nodes replaced by Karpenter.
type KarpenterSpec struct {
	// ReplaceTimeout is how long a released node may take to disappear. Default 45m.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	ReplaceTimeout *metav1.Duration `json:"replaceTimeout,omitempty"`
}

// Key returns the key of the single provisioner set, "" when none is.
func (p *ProvisionerSpec) Key() string {
	if p != nil && p.Karpenter != nil {
		return ProvisionerKarpenter
	}
	return ""
}

// ProvisionerFor returns the provisioner key of a group, "" for a group patched in place.
func (p *PatchPlan) ProvisionerFor(group string) string {
	return p.Spec.Groups[group].Provisioner.Key()
}

// ReplaceTimeoutFor resolves the replace timeout of a group: group value, then plan value, then default.
func (p *PatchPlan) ReplaceTimeoutFor(group string) time.Duration {
	timeout := DefaultReplaceTimeout
	for _, s := range []*ProvisionerSpec{p.Spec.Provisioner, p.Spec.Groups[group].Provisioner} {
		if s != nil && s.Karpenter != nil && s.Karpenter.ReplaceTimeout != nil {
			timeout = s.Karpenter.ReplaceTimeout.Duration
		}
	}
	return timeout
}

// HoldOwner is the owner written on the nodes this plan holds: the auto-update template for child
// plans, so a later plan for the same template takes over the holds, else the plan itself.
func (p *PatchPlan) HoldOwner() string {
	if parent := p.Labels[LabelParentPlan]; parent != "" {
		return parent
	}
	return p.Name
}

// DefaultHookTimeout is how long a hook Job may run when its timeout is unset.
const DefaultHookTimeout = 10 * time.Minute

// HookStage is when a hook runs: before (pre) or after (post) the plan or group, or before
// (preNode) or after (postNode) each of its nodes.
type HookStage string

const (
	HookPre      HookStage = "pre"
	HookPost     HookStage = "post"
	HookPreNode  HookStage = "preNode"
	HookPostNode HookStage = "postNode"
)

// HookOnFailure is what a failed hook does to the rollout.
// +kubebuilder:validation:Enum=Fail;Ignore
type HookOnFailure string

const (
	HookOnFailureFail   HookOnFailure = "Fail"
	HookOnFailureIgnore HookOnFailure = "Ignore"
)

// HooksSpec lists the hooks run before and after a plan or group and before and after each of its
// nodes, each list in order, one at a time.
type HooksSpec struct {
	// Pre hooks run before the first node is touched. A failure stops the rollout (plan hooks) or
	// the group (group hooks); the remaining pre hooks are skipped.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Pre []Hook `json:"pre,omitempty"`

	// Post hooks run once the plan or group finished, whether it succeeded, failed or was
	// cancelled. A failure is recorded and the next post hook still runs.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Post []Hook `json:"post,omitempty"`

	// PreNode hooks run before each node, after its health gate and before it is cordoned. A
	// failure fails the node; the remaining preNode hooks are skipped and postNode hooks still run.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +optional
	PreNode []Hook `json:"preNode,omitempty"`

	// PostNode hooks run after each node that reached its preNode hooks, whether it succeeded or
	// failed. A failure is recorded and the next postNode hook still runs.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +optional
	PostNode []Hook `json:"postNode,omitempty"`
}

// Stage returns the hooks of stage; h may be nil.
func (h *HooksSpec) Stage(stage HookStage) []Hook {
	if h == nil {
		return nil
	}
	switch stage {
	case HookPre:
		return h.Pre
	case HookPost:
		return h.Post
	case HookPreNode:
		return h.PreNode
	case HookPostNode:
		return h.PostNode
	}
	return nil
}

// Hook is a container run as a Kubernetes Job in an allowed hook namespace, as a non-root user
// (65532) with all capabilities dropped and a read-only root filesystem; /tmp is writable.
type Hook struct {
	// Name identifies the hook within its list.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Image is the container image to run.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// +optional
	Command []string `json:"command,omitempty"`

	// +optional
	Args []string `json:"args,omitempty"`

	// ServiceAccountName is the ServiceAccount the hook runs as, in the hook's namespace.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// Namespace is where the hook's Job runs; ServiceAccountName, EnvFrom and secretKeyRef are
	// resolved there. It must be one of the namespaces the operator allows for hooks
	// (--hook-namespaces); with none, hooks are rejected. Required when the operator allows more
	// than one; it may only be omitted when exactly one is allowed.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Env sets environment variables of the hook container. Names starting with KANGAL_ are
	// reserved for the variables the operator injects and fail preflight.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// EnvFrom sets environment variables from Secrets or ConfigMaps in the hook's namespace.
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// Timeout is how long the hook Job may run before it fails. Default 10m.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// BackoffLimit is the number of retries of a failing hook pod. Default 0.
	// +kubebuilder:validation:Minimum=0
	// +optional
	BackoffLimit *int32 `json:"backoffLimit,omitempty"`

	// OnFailure is Fail (default), the failure counts as described for the hook's stage, or
	// Ignore, the hook is recorded as Ignored and the rollout continues as if it succeeded.
	// +optional
	OnFailure HookOnFailure `json:"onFailure,omitempty"`
}

// DefaultVolumeDetachTimeout is how long a drained node may wait for its volumes to detach when unset.
const DefaultVolumeDetachTimeout = 5 * time.Minute

// VolumeDetachOnTimeout is what happens when volumes are still attached after volumeDetach.timeout.
// +kubebuilder:validation:Enum=Fail;Continue;ContinueIfOrphaned
type VolumeDetachOnTimeout string

const (
	VolumeDetachFail     VolumeDetachOnTimeout = "Fail"
	VolumeDetachContinue VolumeDetachOnTimeout = "Continue"
	// VolumeDetachContinueIfOrphaned continues only when no pod left on the node uses the attached volumes.
	VolumeDetachContinueIfOrphaned VolumeDetachOnTimeout = "ContinueIfOrphaned"
)

// VolumeDetachSpec configures the wait for storage.k8s.io VolumeAttachments to leave a drained node.
type VolumeDetachSpec struct {
	// Enabled turns the wait on (default true). Nodes without VolumeAttachments and single-node
	// clusters never wait.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Timeout is the longest a drained node waits for its volumes to detach. Default 5m.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// OnTimeout is Fail (the PatchJob fails, counted by failurePolicy), Continue (upgrade anyway
	// and record a warning Event) or ContinueIfOrphaned (continue only when no pod left on the node
	// uses the remaining volumes, otherwise fail). Default Fail.
	// +optional
	OnTimeout VolumeDetachOnTimeout `json:"onTimeout,omitempty"`
}

// VolumeDetachFor resolves the volume detach settings of a group: group value, then plan value,
// then default.
func (p *PatchPlan) VolumeDetachFor(group string) (enabled bool, timeout time.Duration, onTimeout VolumeDetachOnTimeout) {
	enabled, timeout, onTimeout = true, DefaultVolumeDetachTimeout, VolumeDetachFail
	for _, v := range []*VolumeDetachSpec{p.Spec.VolumeDetach, p.Spec.Groups[group].VolumeDetach} {
		if v == nil {
			continue
		}
		if v.Enabled != nil {
			enabled = *v.Enabled
		}
		if v.Timeout != nil {
			timeout = v.Timeout.Duration
		}
		if v.OnTimeout != "" {
			onTimeout = v.OnTimeout
		}
	}
	return enabled, timeout, onTimeout
}

// Defaults of spec.prePull.
const (
	DefaultPrePullConcurrency = 2
	DefaultPrePullTimeout     = 10 * time.Minute
)

// PrePullMode selects which nodes are pulled before scheduling continues.
// +kubebuilder:validation:Enum=all;perGroup
type PrePullMode string

const (
	// PrePullAll pulls onto every node of the rollout before the first one is patched.
	PrePullAll PrePullMode = "all"
	// PrePullPerGroup pulls onto the nodes of a group right before that group starts.
	PrePullPerGroup PrePullMode = "perGroup"
)

// PrePullSpec configures pulling the installer image onto nodes before they are cordoned, so
// registry, schematic or tag problems show up before any node is touched.
type PrePullSpec struct {
	// Enabled turns pre-pulling on (default true). Disable it for air-gapped clusters or
	// constrained links.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Mode is all (default) or perGroup.
	// +optional
	Mode PrePullMode `json:"mode,omitempty"`

	// Concurrency is the number of nodes pulling at the same time. Default 2.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Concurrency int `json:"concurrency,omitempty"`

	// Timeout is how long a node may keep failing to pull, retrying with backoff, before it counts
	// as one failure towards failurePolicy.maxFailures and is upgraded without a pre-pulled image.
	// Default 10m.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// PrePull resolves spec.prePull with its defaults. Enabled is false when the plan has no Talos target.
func (p *PatchPlan) PrePull() (enabled bool, mode PrePullMode, concurrency int, timeout time.Duration) {
	enabled, mode, concurrency, timeout = p.Spec.Target.TalosVersion != "", PrePullAll, DefaultPrePullConcurrency, DefaultPrePullTimeout
	if s := p.Spec.PrePull; s != nil {
		if s.Enabled != nil {
			enabled = enabled && *s.Enabled
		}
		if s.Mode != "" {
			mode = s.Mode
		}
		if s.Concurrency > 0 {
			concurrency = s.Concurrency
		}
		if s.Timeout != nil {
			timeout = s.Timeout.Duration
		}
	}
	return enabled, mode, concurrency, timeout
}

// Defaults of spec.etcdSnapshot.
const (
	DefaultEtcdSnapshotTimeout    = 10 * time.Minute
	DefaultEtcdSnapshotStaleAfter = time.Hour
)

// EtcdSnapshotSpec configures the etcd snapshot taken before control plane nodes are upgraded. A
// snapshot older than staleAfter is retaken before the next control plane node. Restore is manual.
// +kubebuilder:validation:XValidation:rule="!self.enabled || (has(self.clusterName) && size(self.clusterName) > 0)",message="etcdSnapshot.clusterName is required when enabled"
type EtcdSnapshotSpec struct {
	// Enabled turns the snapshot on.
	Enabled bool `json:"enabled"`

	// ClusterName is the folder the snapshots are stored in, so one bucket can serve many clusters.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern="^([a-z0-9]([a-z0-9-]*[a-z0-9])?)?$"
	// +optional
	ClusterName string `json:"clusterName,omitempty"`

	// S3 is the destination of the snapshots.
	S3 EtcdSnapshotS3 `json:"s3"`

	// Retain is how many snapshots to keep per plan; older ones are deleted together with their
	// checksums. Zero keeps everything.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Retain int `json:"retain,omitempty"`

	// Timeout is how long taking and uploading a snapshot may keep failing, retrying with backoff,
	// before it counts as one failure towards failurePolicy.maxFailures. Default 10m.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// StaleAfter is the age after which a snapshot is retaken before the next control plane node.
	// At least 5m. Default 1h.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	StaleAfter *metav1.Duration `json:"staleAfter,omitempty"`
}

// EtcdSnapshotS3 locates the bucket the snapshots are uploaded to.
type EtcdSnapshotS3 struct {
	// Bucket is the bucket name.
	// +kubebuilder:validation:MinLength=1
	Bucket string `json:"bucket"`

	// Prefix is prepended to the object key, which is <prefix>/<clusterName>/<plan>/<time>-<version>.snapshot.
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// Region of the bucket.
	// +optional
	Region string `json:"region,omitempty"`

	// Endpoint is set for MinIO, Ceph, R2 and similar.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// ForcePathStyle uses path-style addressing, usually needed for MinIO.
	// +optional
	ForcePathStyle bool `json:"forcePathStyle,omitempty"`

	// SecretRef references a Secret in the operator namespace with AWS_ACCESS_KEY_ID and
	// AWS_SECRET_ACCESS_KEY. Without it the ambient credentials (IRSA, Pod Identity) are used.
	// +optional
	SecretRef *SecretReference `json:"secretRef,omitempty"`

	// KMSKeyID requests SSE-KMS with this key; without it SSE-S3 is requested.
	// +optional
	KMSKeyID string `json:"kmsKeyID,omitempty"`
}

// EtcdSnapshotState is the outcome of the latest etcd snapshot attempt.
// +kubebuilder:validation:Enum=Succeeded;Failed;Skipped
type EtcdSnapshotState string

const (
	EtcdSnapshotSucceeded EtcdSnapshotState = "Succeeded"
	// EtcdSnapshotFailed means the snapshot kept failing for etcdSnapshot.timeout. The other fields
	// then describe the last successful snapshot, if there is one.
	EtcdSnapshotFailed EtcdSnapshotState = "Failed"
	// EtcdSnapshotSkipped means etcd is not managed by Talos (healthGate.etcd is false).
	EtcdSnapshotSkipped EtcdSnapshotState = "Skipped"
)

// EtcdSnapshotStatus describes the latest etcd snapshot.
type EtcdSnapshotStatus struct {
	State EtcdSnapshotState `json:"state"`

	// +optional
	Bucket string `json:"bucket,omitempty"`
	// Key is the object key of the snapshot; the checksum is stored at <key>.sha256.
	// +optional
	Key string `json:"key,omitempty"`
	// Size is the snapshot size in bytes.
	// +optional
	Size int64 `json:"size,omitempty"`
	// +optional
	SHA256 string `json:"sha256,omitempty"`
	// +optional
	TakenAt *metav1.Time `json:"takenAt,omitempty"`
	// Node is the control plane node the snapshot was taken from.
	// +optional
	Node string `json:"node,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// EtcdSnapshot resolves spec.etcdSnapshot with its defaults. spec is nil when the feature is off.
func (p *PatchPlan) EtcdSnapshot() (spec *EtcdSnapshotSpec, timeout, staleAfter time.Duration) {
	spec = p.Spec.EtcdSnapshot
	if spec == nil || !spec.Enabled {
		return nil, 0, 0
	}
	timeout, staleAfter = DefaultEtcdSnapshotTimeout, DefaultEtcdSnapshotStaleAfter
	if spec.Timeout != nil {
		timeout = spec.Timeout.Duration
	}
	if spec.StaleAfter != nil {
		staleAfter = max(spec.StaleAfter.Duration, 5*time.Minute)
	}
	return spec, timeout, staleAfter
}

// DefaultHealthGateTimeout is how long a node may wait for the health gate when unset.
const DefaultHealthGateTimeout = 10 * time.Minute

// HealthGateSpec configures the built-in health gate: the node is Ready in Kubernetes, Talos
// reports it running and ready, every control plane node is Ready and, for control plane nodes,
// etcd has one healthy voting member per control plane node and a leader.
// +kubebuilder:validation:XValidation:rule="!has(self.timeout) || duration(self.timeout) > duration('0s')",message="healthGate.timeout must be greater than 0"
type HealthGateSpec struct {
	// Etcd enables the etcd membership check for control plane nodes (default true). DANGEROUS:
	// disabling it can take down an etcd member while quorum is already degraded and lose the
	// cluster. Only for emergencies.
	// +optional
	Etcd *bool `json:"etcd,omitempty"`

	// Timeout bounds every health wait, default 10m: healthChecks failing before a node of the
	// group is scheduled (counted as one failure towards failurePolicy, then the wait restarts), and
	// a node waiting in HealthGate before drain or PostRebootHealth after reboot (its PatchJob fails).
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// HealthGateFor resolves the health gate of a group: group value, then plan value, then default.
func (p *PatchPlan) HealthGateFor(group string) (etcd bool, timeout time.Duration) {
	etcd, timeout = true, DefaultHealthGateTimeout
	for _, g := range []*HealthGateSpec{p.Spec.HealthGate, p.Spec.Groups[group].HealthGate} {
		if g == nil {
			continue
		}
		if g.Etcd != nil {
			etcd = *g.Etcd
		}
		if g.Timeout != nil {
			timeout = g.Timeout.Duration
		}
	}
	return etcd, timeout
}

// HealthCheck is a CEL expression evaluated against one named object or every object matching a
// label selector. The object's metadata, spec and status are bound as variables of the same name
// and the whole object as "object".
// +kubebuilder:validation:XValidation:rule="has(self.name) != has(self.labelSelector)",message="exactly one of name and labelSelector must be set"
type HealthCheck struct {
	// Description names the check in status, messages and Events. Unique within its list.
	// +kubebuilder:validation:MinLength=1
	Description string `json:"description"`

	// APIVersion of the checked object, e.g. "apps/v1".
	// +kubebuilder:validation:MinLength=1
	APIVersion string `json:"apiVersion"`

	// Kind of the checked object, e.g. "Deployment".
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`

	// Name selects a single object.
	// +optional
	Name string `json:"name,omitempty"`

	// Namespace of the object(s). Omit for cluster-scoped kinds; with labelSelector it also
	// selects across all namespaces.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// LabelSelector selects a set of objects; all must satisfy expr and at least one must exist.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// Expr is a CEL expression that must evaluate to true. Evaluation errors count as failing.
	// +kubebuilder:validation:MinLength=1
	Expr string `json:"expr"`

	// StableFor is how long the check must pass continuously before it counts as passing.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	// +optional
	StableFor *metav1.Duration `json:"stableFor,omitempty"`

	// SkipAfterPreHooks evaluates the check only until a pre hook of the plan or of the group being
	// scheduled has started, for checks that a hook deliberately breaks (e.g. a maintenance flag).
	// +optional
	SkipAfterPreHooks bool `json:"skipAfterPreHooks,omitempty"`
}

// Built-in group names that are always available without being declared under spec.groups.
const (
	GroupWorkers      = "workers"
	GroupControlPlane = "controlPlane"
)

// GroupSpec configures a node group.
type GroupSpec struct {
	// Selector filters the nodes picked by spec.nodeSelector. Required for custom groups and
	// not allowed for the built-in "workers" and "controlPlane" groups.
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`

	// Concurrency is the maximum number of nodes of this group patched at the same time.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	Concurrency int `json:"concurrency,omitempty"`

	// HealthChecks are evaluated, in addition to the plan-wide ones, before each node of this
	// group is scheduled.
	// +listType=map
	// +listMapKey=description
	// +kubebuilder:validation:MaxItems=32
	// +optional
	HealthChecks []HealthCheck `json:"healthChecks,omitempty"`

	// HealthGate overrides the plan's healthGate fields for nodes of this group.
	// +optional
	HealthGate *HealthGateSpec `json:"healthGate,omitempty"`

	// VolumeDetach overrides the plan's volumeDetach fields for nodes of this group.
	// +optional
	VolumeDetach *VolumeDetachSpec `json:"volumeDetach,omitempty"`

	// Hooks run around this group: pre hooks once before its first node is scheduled, post hooks
	// once it finished, preNode and postNode hooks around each of its nodes, inside the plan's. A
	// failing pre hook stops the group and counts once towards failurePolicy.
	// +optional
	Hooks *HooksSpec `json:"hooks,omitempty"`

	// Provisioner marks the group as managed by a provisioner: its nodes are replaced with nodes
	// booting the target image instead of being upgraded in place. Unset fields default to
	// spec.provisioner.
	// +optional
	Provisioner *ProvisionerSpec `json:"provisioner,omitempty"`
}

// StrategySpec defines how groups are rolled out.
type StrategySpec struct {
	// Order lists the groups from first to last. Every group completes before the next one starts,
	// and a node matching several groups is patched by the first one listed. Nodes matching no
	// listed group are not patched. The order is used exactly as written.
	// +kubebuilder:default={controlPlane,workers}
	// +kubebuilder:validation:MaxItems=34
	// +listType=set
	Order []string `json:"order,omitempty"`
}

// FailurePolicyType selects how node failures affect the rollout.
// +kubebuilder:validation:Enum=Halt;Pause
type FailurePolicyType string

const (
	// FailurePolicyHalt marks the plan Failed once maxFailures nodes have failed.
	FailurePolicyHalt FailurePolicyType = "Halt"
	// FailurePolicyPause pauses the plan once maxFailures nodes have failed so a user can inspect,
	// retry nodes and resume.
	FailurePolicyPause FailurePolicyType = "Pause"
)

// FailurePolicySpec defines what happens when nodes fail. It never affects concurrency.
type FailurePolicySpec struct {
	// Type is Halt (mark the plan Failed) or Pause (set spec.paused so the failure can be inspected;
	// setting paused back to false resumes and accepts the failures seen so far). Already running
	// nodes are never interrupted.
	// +kubebuilder:default=Halt
	Type FailurePolicyType `json:"type,omitempty"`

	// MaxFailures is the number of failed nodes that triggers the policy. 0 is treated as 1.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	MaxFailures int `json:"maxFailures,omitempty"`
}

// Exceeded reports whether the number of new failed nodes has reached the policy threshold.
func (f FailurePolicySpec) Exceeded(newFailures int) bool {
	return newFailures >= max(f.MaxFailures, 1)
}

// DefaultHistoryRetention is how long finished rollout history is kept when unset.
const DefaultHistoryRetention = 180 * 24 * time.Hour

// RetentionSpec defines how long finished rollout history is kept.
type RetentionSpec struct {
	// History is how long the PatchJobs of a finished PatchPlan are kept after the plan completed,
	// failed or was cancelled. Only terminal PatchJobs are ever removed. Once removed the plan is
	// frozen; create a new PatchPlan to roll out again.
	// +kubebuilder:default="4320h"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(s|m|h))+$"
	History metav1.Duration `json:"history,omitempty"`
}

// HistoryRetention returns how long finished PatchJobs are kept.
func (p *PatchPlan) HistoryRetention() time.Duration {
	if p.Spec.Retention.History.Duration <= 0 {
		return DefaultHistoryRetention
	}
	return p.Spec.Retention.History.Duration
}

// DefaultRebootTimeout and DefaultKubernetesUpgradeTimeout apply when the plan leaves the field unset.
const (
	DefaultRebootTimeout            = 10 * time.Minute
	DefaultKubernetesUpgradeTimeout = 10 * time.Minute
)

// RebootTimeout returns how long a node may take to reboot and become ready.
func (p *PatchPlan) RebootTimeout() time.Duration {
	if p.Spec.RebootTimeout.Duration <= 0 {
		return DefaultRebootTimeout
	}
	return p.Spec.RebootTimeout.Duration
}

// KubernetesUpgradeTimeout returns how long the kubelet and control plane static pods may take to report the new version.
func (p *PatchPlan) KubernetesUpgradeTimeout() time.Duration {
	if p.Spec.KubernetesUpgradeTimeout.Duration <= 0 {
		return DefaultKubernetesUpgradeTimeout
	}
	return p.Spec.KubernetesUpgradeTimeout.Duration
}

// MaintenanceSpec defines maintenance windows for patching operations
type MaintenanceSpec struct {
	// ExcludeDates is a list of dates in YYYY-MM-DD format (e.g., "2026-12-24") when patching is not allowed
	// +kubebuilder:validation:items:Pattern="^[0-9]{4}-[0-9]{2}-[0-9]{2}$"
	// +optional
	ExcludeDates []string `json:"excludeDates,omitempty"`

	// Windows defines time windows when patching is allowed
	// +optional
	Windows []MaintenanceWindow `json:"windows,omitempty"`

	// TimeZone is the IANA time zone name (e.g., "Europe/Copenhagen") in which windows and
	// excludeDates are evaluated, including daylight saving transitions. Defaults to UTC.
	// +optional
	TimeZone string `json:"timeZone,omitempty"`
}

// MaintenanceWindow defines a time window for patching
type MaintenanceWindow struct {
	// Days is a list of weekdays when this window applies (e.g., ["Monday", "Friday"])
	// If empty or omitted, applies to all days
	// +kubebuilder:validation:items:Pattern=`(?i)^(mon(day)?|tue(sday)?|wed(nesday)?|thu(rsday)?|fri(day)?|sat(urday)?|sun(day)?|any|all)$`
	// +optional
	Days []string `json:"days,omitempty"`

	// StartTime is the start time in HH:MM format (e.g., "01:00"), in the maintenance timeZone
	// +kubebuilder:validation:Pattern="^([01][0-9]|2[0-3]):[0-5][0-9]$"
	StartTime string `json:"startTime"`

	// EndTime is the end time in HH:MM format (e.g., "05:00"), in the maintenance timeZone
	// +kubebuilder:validation:Pattern="^([01][0-9]|2[0-3]):[0-5][0-9]$"
	EndTime string `json:"endTime"`

	// Disabled temporarily disables this maintenance window
	// +kubebuilder:default=false
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

// TalosConfig contains configuration for connecting to Talos API
type TalosConfig struct {
	// Endpoints is a list of Talos API endpoints
	// +optional
	Endpoints []string `json:"endpoints,omitempty"`

	// SecretRef references a Secret in the operator namespace holding either a talosconfig under the key
	// "config" (as generated by Talos for a talos.dev ServiceAccount) or raw or base64-encoded PEM keys
	// ca.crt, tls.crt and tls.key. If omitted, the Secret "kangal-patch-talos" generated by Talos for the
	// Helm chart's talos.dev ServiceAccount is used.
	// +optional
	SecretRef *SecretReference `json:"secretRef,omitempty"`

	// CertExpiryWarningDays makes preflight warn when the client certificate expires within this many
	// days. Zero disables the warning. It never applies to credentials Talos reissues itself, such as
	// the Secret generated for a talos.dev ServiceAccount.
	// +kubebuilder:default=14
	// +kubebuilder:validation:Minimum=0
	// +optional
	CertExpiryWarningDays int32 `json:"certExpiryWarningDays"`
}

// SecretReference contains a reference to a Secret
type SecretReference struct {
	// Name is the name of the secret
	Name string `json:"name"`

	// Namespace is the namespace of the secret
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// PatchPlanStatus defines the observed state of PatchPlan
type PatchPlanStatus struct {
	// Phase represents the current phase of the patching operation
	// +kubebuilder:validation:Enum=Pending;Preflighting;PrePulling;PreHooks;SnapshottingEtcd;InProgress;Paused;Cancelled;Completed;Failed;Watching
	Phase PatchPhase `json:"phase,omitempty"`

	// AutoUpdate reports the release watcher state. Only set on auto-update templates.
	// +optional
	AutoUpdate *AutoUpdateStatus `json:"autoUpdate,omitempty"`

	// TargetTalosVersion is the display Talos version extracted from spec.target
	// +optional
	TargetTalosVersion string `json:"targetTalosVersion,omitempty"`

	// TargetKubernetesVersion is the display Kubernetes version extracted from spec.target
	// +optional
	TargetKubernetesVersion string `json:"targetKubernetesVersion,omitempty"`

	// KubeProxyUpgraded indicates whether the cluster-wide kube-proxy DaemonSet image has been
	// rolled out to match spec.target.kubernetesVersion. Only meaningful when kubernetesVersion is
	// set; control plane nodes are upgraded before this is attempted, and worker nodes wait for it.
	// +optional
	KubeProxyUpgraded bool `json:"kubeProxyUpgraded,omitempty"`

	// TotalNodes is the number of unique nodes the rollout covers: selected by nodeSelector and
	// claimed by a group in strategy.order.
	TotalNodes int `json:"totalNodes,omitempty"`

	// PendingNodes is the number of nodes that have no PatchJob yet (derived from PatchJobs)
	// +kubebuilder:default=0
	PendingNodes int `json:"pendingNodes"`

	// RunningNodes is the number of nodes with a PatchJob that has not finished (derived from PatchJobs)
	// +kubebuilder:default=0
	RunningNodes int `json:"runningNodes"`

	// CompletedNodes is the number of nodes successfully patched (derived from PatchJobs)
	// +kubebuilder:default=0
	CompletedNodes int `json:"completedNodes"`

	// FailedNodes is the number of nodes that failed to patch (derived from PatchJobs)
	// +kubebuilder:default=0
	FailedNodes int `json:"failedNodes"`

	// Groups reports the rollout progress per group, in strategy.order.
	// +listType=map
	// +listMapKey=name
	// +optional
	Groups []GroupStatus `json:"groups,omitempty"`

	// FailuresAcknowledged is the number of failed nodes a user accepted by resuming a plan that
	// the Pause failure policy paused. Only failures beyond it count towards the policy.
	// +optional
	FailuresAcknowledged int `json:"failuresAcknowledged,omitempty"`

	// HealthCheckFailures is the number of times health checks kept failing longer than
	// healthGate.timeout before a node was scheduled. Each counts like a failed node towards
	// failurePolicy.maxFailures.
	// +optional
	HealthCheckFailures int `json:"healthCheckFailures,omitempty"`

	// HealthChecks is the latest result of the health checks evaluated in the last scheduling round.
	// +optional
	HealthChecks []HealthCheckStatus `json:"healthChecks,omitempty"`

	// PrePulledNodes records the nodes whose installer image pre-pull has finished. Failed entries
	// count like failed nodes towards failurePolicy.maxFailures.
	// +listType=map
	// +listMapKey=node
	// +optional
	PrePulledNodes []PrePulledNode `json:"prePulledNodes,omitempty"`

	// Hooks records every hook started, so none is run twice.
	// +optional
	Hooks []HookStatus `json:"hooks,omitempty"`

	// EtcdSnapshot is the latest etcd snapshot of the plan. Only set when spec.etcdSnapshot is enabled.
	// +optional
	EtcdSnapshot *EtcdSnapshotStatus `json:"etcdSnapshot,omitempty"`

	// EtcdSnapshotFailures is the number of times the etcd snapshot kept failing longer than
	// etcdSnapshot.timeout. Each counts like a failed node towards failurePolicy.maxFailures.
	// +optional
	EtcdSnapshotFailures int `json:"etcdSnapshotFailures,omitempty"`

	// HistoryPurged is set once the finished PatchJobs were removed after spec.retention.history.
	// The plan is frozen from then on.
	// +optional
	HistoryPurged bool `json:"historyPurged,omitempty"`

	// LastNodeScheduledAt is when the last PatchJob was created
	// Used to enforce DelayBetweenNodes
	// +optional
	LastNodeScheduledAt *metav1.Time `json:"lastNodeScheduledAt,omitempty"`

	// Message contains human-readable message about current state
	// +optional
	Message string `json:"message,omitempty"`

	// StartTime is when the patching operation started
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// CompletionTime is when the patching operation completed
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// NodeCutoffTime is the creation time of the newest node preflight checked, set when preflight
	// first passes and never changed afterwards. Nodes created later are left out of the rollout,
	// except in provisioner groups, where image.activatedTime is the cutoff instead.
	// +optional
	NodeCutoffTime *metav1.Time `json:"nodeCutoffTime,omitempty"`

	// Image is the image published for provisioner groups.
	// +optional
	Image *ImageStatus `json:"image,omitempty"`

	// Conditions represent the latest available observations of the PatchPlan's state
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GroupStatus is the rollout progress of one group.
type GroupStatus struct {
	// Name is the group name.
	Name string `json:"name"`

	// Concurrency is the configured maximum of simultaneously active PatchJobs.
	Concurrency int `json:"concurrency"`

	// Active is the number of Leases currently held by the group.
	Active int `json:"active"`

	// Total is the number of unique nodes this group schedules.
	Total int `json:"total"`

	// Pending is the number of nodes without a PatchJob yet.
	Pending int `json:"pending"`

	// Running is the number of nodes whose PatchJob has not finished.
	Running int `json:"running"`

	// Completed is the number of nodes patched successfully.
	Completed int `json:"completed"`

	// Failed is the number of nodes whose PatchJob failed.
	Failed int `json:"failed"`
}

// ImageStatus is the image published for the provisioner groups of a plan.
type ImageStatus struct {
	// SchematicID is target.schematicID, or the schematic every provisioner node reported in preflight.
	// +optional
	SchematicID string `json:"schematicID,omitempty"`

	// ActivatedTime is when every involved node class listed all images; provisioner nodes created
	// later boot the target image and are left out of the rollout.
	// +optional
	ActivatedTime *metav1.Time `json:"activatedTime,omitempty"`

	// Images holds one image per node architecture.
	// +listType=map
	// +listMapKey=architecture
	// +optional
	Images []PublishedImage `json:"images,omitempty"`
}

// PublishedImage is the image published for one architecture.
type PublishedImage struct {
	Architecture string `json:"architecture"`

	// ImageID is set once the publish Job succeeded.
	// +optional
	ImageID string `json:"imageID,omitempty"`

	// Job is the name of the publish Job in the operator namespace.
	Job string `json:"job"`

	// +optional
	Message string `json:"message,omitempty"`
}

// HealthCheckStatus is the latest result of one health check.
type HealthCheckStatus struct {
	// Group is the group that declares the check; empty for plan-wide checks.
	// +optional
	Group string `json:"group,omitempty"`

	Description string `json:"description"`

	Passing bool `json:"passing"`

	// +optional
	Message string `json:"message,omitempty"`

	// LastTransitionTime is when Passing last changed (or the failing wait was counted as a failure).
	LastTransitionTime metav1.Time `json:"lastTransitionTime"`

	// LastProbeTime is when the check was last evaluated.
	LastProbeTime metav1.Time `json:"lastProbeTime"`
}

// HookPhase is the state of a hook Job.
// +kubebuilder:validation:Enum=Running;Succeeded;Failed;Ignored
type HookPhase string

const (
	HookRunning   HookPhase = "Running"
	HookSucceeded HookPhase = "Succeeded"
	HookFailed    HookPhase = "Failed"
	// HookIgnored is a failed hook whose onFailure is Ignore.
	HookIgnored HookPhase = "Ignored"
)

// HookStatus is the state of one hook.
type HookStatus struct {
	// Group is the group that declares the hook; empty for plan hooks.
	// +optional
	Group string `json:"group,omitempty"`

	Stage HookStage `json:"stage"`
	Name  string    `json:"name"`

	// Job is the name of the hook's Job.
	Job string `json:"job"`

	// Namespace is the namespace of the hook's Job; empty when the hook was rejected before a Job
	// was created.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	Phase HookPhase `json:"phase"`

	// +optional
	Message string `json:"message,omitempty"`

	StartTime metav1.Time `json:"startTime"`

	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
}

// PrePullResult is the outcome of pre-pulling the installer image onto one node.
// +kubebuilder:validation:Enum=Pulled;Skipped;Failed
type PrePullResult string

const (
	PrePullPulled PrePullResult = "Pulled"
	// PrePullSkipped means there was nothing to pull (node already at target) or the node's Talos
	// has no image API.
	PrePullSkipped PrePullResult = "Skipped"
	// PrePullFailed means the pull kept failing for prePull.timeout; the node is upgraded anyway.
	PrePullFailed PrePullResult = "Failed"
)

// PrePulledNode is the pre-pull outcome of one node.
type PrePulledNode struct {
	Node string `json:"node"`

	// UID of the Node; a recreated node is pulled again.
	UID string `json:"uid"`

	// +optional
	Image string `json:"image,omitempty"`

	Result PrePullResult `json:"result"`

	// +optional
	Message string `json:"message,omitempty"`
}

// PatchPhase represents the phase of patching operation
type PatchPhase string

const (
	PatchPhasePending      PatchPhase = "Pending"
	PatchPhasePreflighting PatchPhase = "Preflighting"
	PatchPhasePrePulling   PatchPhase = "PrePulling"
	PatchPhasePreHooks     PatchPhase = "PreHooks"
	// PatchPhaseSnapshottingEtcd is the phase while the etcd snapshot before a control plane node is taken.
	PatchPhaseSnapshottingEtcd PatchPhase = "SnapshottingEtcd"
	PatchPhaseInProgress       PatchPhase = "InProgress"
	PatchPhasePaused           PatchPhase = "Paused"
	PatchPhaseCancelled        PatchPhase = "Cancelled"
	PatchPhaseCompleted        PatchPhase = "Completed"
	PatchPhaseFailed           PatchPhase = "Failed"
	// PatchPhaseWatching is the phase of an auto-update template that is waiting for new releases.
	PatchPhaseWatching PatchPhase = "Watching"
)

// LabelParentPlan is set on child PatchPlans created by an auto-update template and holds the
// template's name.
const LabelParentPlan = "kangalpatch.ozalp.dk/parent"

// Annotations of the promotion gate. AnnotationPromotionOverride is set by the user on an auto-update
// template and names one release that bypasses the gate; the operator never changes it. It stops
// mattering once that release is rolled out. AnnotationPromotionOverridden is set by the operator on
// the child PatchPlan created for the overridden release.
const (
	AnnotationPromotionOverride   = "kangalpatch.ozalp.dk/promotion-override"
	AnnotationPromotionOverridden = "kangalpatch.ozalp.dk/promotion-overridden"
)

// AnnotationSlackFieldPrefix marks annotations on an auto-update template that are shown as fields in
// its Slack approval message: slack.kangalpatch.ozalp.dk/environment: Production is shown as
// "Environment: Production".
const AnnotationSlackFieldPrefix = "slack.kangalpatch.ozalp.dk/"

// Annotations set on a child PatchPlan whose release was approved in Slack. They locate the release
// message; the rollout status is posted as a reply in its thread. The operator keeps the status
// message in annotations, not in status, so that it is never lost to a pruned CRD field and a
// message is never posted twice: AnnotationSlackStatusTS is the message, AnnotationSlackStatusKey
// what it shows and AnnotationSlackFailures the failed nodes already announced.
const (
	AnnotationSlackChannel   = "kangalpatch.ozalp.dk/slack-channel"
	AnnotationSlackThread    = "kangalpatch.ozalp.dk/slack-thread"
	AnnotationSlackStatusTS  = "kangalpatch.ozalp.dk/slack-status-ts"
	AnnotationSlackStatusKey = "kangalpatch.ozalp.dk/slack-status-key"
	AnnotationSlackFailures  = "kangalpatch.ozalp.dk/slack-failures"
)

// Labels set on the PatchJobs and Leases a PatchPlan creates. A Lease is the concurrency slot of
// one active PatchJob, so counting Leases by plan and group gives the live concurrency.
const (
	LabelPatchPlan = "kangalpatch.ozalp.dk/patchplan"
	LabelGroup     = "kangalpatch.ozalp.dk/group"
	LabelNode      = "kangalpatch.ozalp.dk/node"
	LabelHookStage = "kangalpatch.ozalp.dk/hook-stage"
)

// LabelHeldBy is set on a Node held by Kangal and names the owner of the hold (PatchPlan.HoldOwner).
const LabelHeldBy = "kangalpatch.ozalp.dk/held-by"

// Tags on published images and snapshots.
const (
	TagTalosVersion = "kangalpatch.ozalp.dk/talos-version"
	TagSchematic    = "kangalpatch.ozalp.dk/schematic"
	TagArch         = "kangalpatch.ozalp.dk/arch"
	TagCluster      = "kangalpatch.ozalp.dk/cluster"
)

// SlackApprovalEnabled reports whether new releases need approval in Slack.
func (a *AutoUpdateSpec) SlackApprovalEnabled() bool {
	return a != nil && a.Approval != nil && a.Approval.Slack != nil && a.Approval.Slack.Enabled
}

// IsAutoUpdateTemplate reports whether the plan only watches for releases and creates child plans.
func (p *PatchPlan) IsAutoUpdateTemplate() bool {
	return p.Spec.Target.AutoUpdate != nil && p.Spec.Target.AutoUpdate.Enabled
}

// ConditionPreflightPassed is the PatchPlan condition type reporting the result of the checks
// that run once before the first PatchJob is created.
const ConditionPreflightPassed = "PreflightPassed"

// +kubebuilder:object:root=true

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="TalosTarget",type=string,JSONPath=`.status.targetTalosVersion`
// +kubebuilder:printcolumn:name="K8sTarget",type=string,JSONPath=`.status.targetKubernetesVersion`
// +kubebuilder:printcolumn:name="Total",type=integer,JSONPath=`.status.totalNodes`
// +kubebuilder:printcolumn:name="Running",type=integer,JSONPath=`.status.runningNodes`
// +kubebuilder:printcolumn:name="Completed",type=integer,JSONPath=`.status.completedNodes`
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=`.status.failedNodes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PatchPlan is the Schema for the patchplans API
type PatchPlan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PatchPlanSpec   `json:"spec,omitempty"`
	Status PatchPlanStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PatchPlanList contains a list of PatchPlan
type PatchPlanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PatchPlan `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &PatchPlan{}, &PatchPlanList{})
		return nil
	})
}
