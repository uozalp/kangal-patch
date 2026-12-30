package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/internal/maintenance"
	"github.com/uozalp/kangal-patch/internal/provisioner"
	"github.com/uozalp/kangal-patch/internal/scheduling"
)

// ImagePublisher configures the Job that publishes the target Talos image for provisioner groups.
type ImagePublisher struct {
	// Image is the operator image, which contains /imagepublisher.
	Image          string
	ServiceAccount string
	// CredentialsSecret is a Secret in the operator namespace with the keys access_key, secret_key
	// and optionally session_token (the Vault AWS secrets engine format). Empty relies on the
	// ServiceAccount (IRSA, Pod Identity).
	CredentialsSecret string
	Region            string
	ClusterName       string
	Bucket            string
	Timeout           time.Duration
}

const (
	requeueForImage       = 10 * time.Second
	requeueForReplacement = 30 * time.Second
	reasonProvisioner     = "ProvisionerInvalid"
)

// +kubebuilder:rbac:groups=batch,namespace=kangal-patch,resources=jobs,verbs=get;list;watch;create

// managedNodes splits the rollout into the nodes of provisioner groups and those patched in place,
// and returns the provisioner key ("" when no group has one).
func managedNodes(patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout) (key string, managed, inPlace []corev1.Node) {
	for i := range rollout.Groups {
		g := &rollout.Groups[i]
		if k := patchPlan.ProvisionerFor(g.Name); k != "" {
			key = k
			managed = append(managed, g.Nodes...)
		} else {
			inPlace = append(inPlace, g.Nodes...)
		}
	}
	return key, managed, inPlace
}

// dropLateNodes leaves out nodes created after preflight passed, unless they already have a job of
// this plan: such nodes skipped preflight and hooks that already ran, so a plan never adopts them.
// Provisioner groups keep every node until the image is activated, as until then new nodes still
// boot the old image and must be held and replaced; later ones boot the target image.
func dropLateNodes(patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout, jobsByNode map[string]*patchv1alpha1.PatchJob) {
	for i := range rollout.Groups {
		g := &rollout.Groups[i]
		cutoff := patchPlan.Status.NodeCutoffTime
		if patchPlan.ProvisionerFor(g.Name) != "" {
			cutoff = nil
			if img := patchPlan.Status.Image; img != nil {
				cutoff = img.ActivatedTime
			}
		}
		if cutoff == nil {
			continue
		}
		g.Nodes = slices.DeleteFunc(g.Nodes, func(n corev1.Node) bool {
			_, hasJob := jobsByNode[n.Name]
			return !hasJob && n.CreationTimestamp.After(cutoff.Time)
		})
	}
}

// activateImage holds the nodes of every provisioner group, publishes the target image and waits
// until the provisioner launches nodes from it. It starts once every group before the first
// provisioner group has finished, is not window-gated (publishing replaces no held node) and
// returns how long to wait, or zero once the image is active.
func (r *PatchPlanReconciler) activateImage(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout, jobsByNode map[string]*patchv1alpha1.PatchJob) (time.Duration, error) {
	if img := patchPlan.Status.Image; img != nil && img.ActivatedTime != nil {
		return 0, nil
	}
	key := ""
	var nodes []corev1.Node
	for i := range rollout.Groups {
		g := &rollout.Groups[i]
		k := patchPlan.ProvisionerFor(g.Name)
		if k == "" {
			if key == "" && !groupFinished(patchPlan, g, jobsByNode) {
				return 0, nil
			}
			continue
		}
		key = k
		for j := range g.Nodes {
			if job, ok := jobsByNode[g.Nodes[j].Name]; !ok || !job.Status.Phase.IsTerminal() {
				nodes = append(nodes, g.Nodes[j])
			}
		}
	}
	if len(nodes) == 0 {
		return 0, nil
	}
	prov := r.Provisioners[key]
	if prov == nil {
		return 0, fmt.Errorf("provisioner %q is not configured", key)
	}

	// Every reconcile holds again, so nodes that appeared since are held before the image is visible.
	if changed, err := prov.Hold(ctx, patchPlan.HoldOwner(), nodes); err != nil || changed {
		return requeueForImage, err
	}
	ids, wait, err := r.publishImages(ctx, patchPlan, nodes)
	if err != nil || wait > 0 {
		return wait, err
	}
	if visible, err := prov.ImageVisible(ctx, nodes, ids); err != nil || !visible {
		if err == nil {
			err = r.setMessage(ctx, patchPlan, fmt.Sprintf("Waiting for %s to list %s", key, strings.Join(ids, ", ")))
		}
		return requeueForImage, err
	}
	return 0, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		s.Image.ActivatedTime = &metav1.Time{Time: time.Now()}
		s.Message = "Image activated: " + strings.Join(ids, ", ")
	})
}

// groupFinished reports whether every node of the group has a terminal job or a pre hook stopped it.
func groupFinished(patchPlan *patchv1alpha1.PatchPlan, g *scheduling.Group, jobsByNode map[string]*patchv1alpha1.PatchJob) bool {
	if preHookFailed(&patchPlan.Status, g.Name) != nil {
		return true
	}
	for i := range g.Nodes {
		if job, ok := jobsByNode[g.Nodes[i].Name]; !ok || !job.Status.Phase.IsTerminal() {
			return false
		}
	}
	return true
}

// publishImages runs the publish Job of every node architecture and returns the image IDs once all
// have succeeded. A failed Job fails the plan until it is deleted, which retries it.
func (r *PatchPlanReconciler) publishImages(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, nodes []corev1.Node) ([]string, time.Duration, error) {
	if r.ImagePublisher == nil {
		return nil, 0, errors.New("the image publisher is not configured")
	}
	var archs []string
	for i := range nodes {
		if a := nodes[i].Labels[corev1.LabelArchStable]; !slices.Contains(archs, a) {
			archs = append(archs, a)
		}
	}
	slices.Sort(archs)

	var ids []string
	for _, arch := range archs {
		if img := publishedImage(patchPlan.Status.Image, arch); img != nil && img.ImageID != "" {
			ids = append(ids, img.ImageID)
			continue
		}
		name := hookJobName(patchPlan.Name, "image", arch)
		var job batchv1.Job
		err := r.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: name}, &job)
		if apierrors.IsNotFound(err) {
			if err := r.createPublishJob(ctx, patchPlan, name, arch); err != nil {
				return nil, 0, err
			}
			if err := r.markInProgress(ctx, patchPlan); err != nil {
				return nil, 0, err
			}
			return nil, requeueForImage, r.saveImage(ctx, patchPlan, patchv1alpha1.PublishedImage{Architecture: arch, Job: name},
				fmt.Sprintf("Publishing the %s image (Job %s/%s)", arch, r.Namespace, name))
		}
		if err != nil {
			return nil, 0, err
		}

		phase, message, done := jobOutcome(&job)
		if !done {
			return nil, requeueForImage, r.setMessage(ctx, patchPlan, fmt.Sprintf("Publishing the %s image (Job %s/%s)", arch, r.Namespace, name))
		}
		id := ""
		if phase == patchv1alpha1.HookSucceeded {
			if id, err = r.publishedImageID(ctx, &job); err != nil {
				message = err.Error()
			}
		}
		if id == "" {
			msg := fmt.Sprintf("image publish Job %s/%s failed: %s; delete the Job to retry", r.Namespace, name, message)
			return nil, requeueWhenPreflightFailed, r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
				setPublishedImage(s, patchv1alpha1.PublishedImage{Architecture: arch, Job: name, Message: message})
				s.Phase, s.Message = patchv1alpha1.PatchPhaseFailed, msg
			})
		}
		if err := r.saveImage(ctx, patchPlan, patchv1alpha1.PublishedImage{Architecture: arch, Job: name, ImageID: id},
			fmt.Sprintf("Published the %s image %s", arch, id)); err != nil {
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	return ids, 0, nil
}

func publishedImage(status *patchv1alpha1.ImageStatus, arch string) *patchv1alpha1.PublishedImage {
	if status == nil {
		return nil
	}
	for i := range status.Images {
		if status.Images[i].Architecture == arch {
			return &status.Images[i]
		}
	}
	return nil
}

func setPublishedImage(s *patchv1alpha1.PatchPlanStatus, img patchv1alpha1.PublishedImage) {
	if s.Image == nil {
		s.Image = &patchv1alpha1.ImageStatus{}
	}
	if cur := publishedImage(s.Image, img.Architecture); cur != nil {
		*cur = img
		return
	}
	s.Image.Images = append(s.Image.Images, img)
}

func (r *PatchPlanReconciler) saveImage(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, img patchv1alpha1.PublishedImage, message string) error {
	return r.updateStatus(ctx, patchPlan, func(s *patchv1alpha1.PatchPlanStatus) {
		setPublishedImage(s, img)
		s.Message = message
	})
}

// publishedImageID reads the image ID the publisher wrote to its termination message.
func (r *PatchPlanReconciler) publishedImageID(ctx context.Context, job *batchv1.Job) (string, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return "", err
	}
	for i := range pods.Items {
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil && t.ExitCode == 0 {
				var out struct {
					ImageID string `json:"imageID"`
				}
				if err := json.Unmarshal([]byte(t.Message), &out); err == nil && out.ImageID != "" {
					return out.ImageID, nil
				}
			}
		}
	}
	return "", fmt.Errorf("no image ID in the termination message of Job %s", job.Name)
}

func (r *PatchPlanReconciler) createPublishJob(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, name, arch string) error {
	pub := r.ImagePublisher
	schematic := patchPlan.Spec.Target.SchematicID
	if schematic == "" && patchPlan.Status.Image != nil {
		schematic = patchPlan.Status.Image.SchematicID
	}
	env := []corev1.EnvVar{
		{Name: "TALOS_VERSION", Value: patchPlan.Spec.Target.TalosVersion},
		{Name: "SCHEMATIC_ID", Value: schematic},
		{Name: "ARCH", Value: arch},
		{Name: "CLUSTER_NAME", Value: pub.ClusterName},
		{Name: "BUCKET", Value: pub.Bucket},
		{Name: "AWS_REGION", Value: pub.Region},
	}
	if pub.CredentialsSecret != "" {
		for _, kv := range [][2]string{{"AWS_ACCESS_KEY_ID", "access_key"}, {"AWS_SECRET_ACCESS_KEY", "secret_key"}, {"AWS_SESSION_TOKEN", "session_token"}} {
			env = append(env, corev1.EnvVar{Name: kv[0], ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: pub.CredentialsSecret},
				Key:                  kv[1],
				Optional:             ptr.To(kv[1] == "session_token"), // static IAM user keys have none
			}}})
		}
	}
	labels := map[string]string{patchv1alpha1.LabelPatchPlan: patchPlan.Name}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](2),
			ActiveDeadlineSeconds:   ptr.To(int64(pub.Timeout.Seconds())),
			TTLSecondsAfterFinished: ptr.To(int32(min(patchPlan.HistoryRetention().Seconds(), math.MaxInt32))),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: pub.ServiceAccount,
					// No Kubernetes API access; IRSA and Pod Identity inject their own token.
					AutomountServiceAccountToken: ptr.To(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						RunAsUser:      ptr.To(int64(hookUser)),
						RunAsGroup:     ptr.To(int64(hookUser)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:    "publish",
						Image:   pub.Image,
						Command: []string{"/imagepublisher"},
						Env:     env,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							ReadOnlyRootFilesystem:   ptr.To(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	}
	if err := ctrl.SetControllerReference(patchPlan, job, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create image publish Job %s/%s: %w", r.Namespace, name, err)
	}
	recordEvent(r.Recorder, patchPlan, corev1.EventTypeNormal, "ImagePublishStarted", "publishing the %s image as Job %s/%s", arch, r.Namespace, name)
	return nil
}

// releaseHolds removes every hold the completed plan still owns, e.g. on nodes found already at target.
func (r *PatchPlanReconciler) releaseHolds(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout) error {
	key, _, _ := managedNodes(patchPlan, rollout)
	prov := r.Provisioners[key]
	if patchPlan.Status.Phase != patchv1alpha1.PatchPhaseCompleted || prov == nil {
		return nil
	}
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes, client.MatchingLabels{patchv1alpha1.LabelHeldBy: patchPlan.HoldOwner()}); err != nil {
		return err
	}
	return prov.Unhold(ctx, patchPlan.HoldOwner(), nodes.Items)
}

// checkProvisioners validates the provisioner groups and returns the schematic their image is built
// from: target.schematicID, or the one every provisioner node runs.
func (r *PatchPlanReconciler) checkProvisioners(ctx context.Context, patchPlan *patchv1alpha1.PatchPlan, rollout *scheduling.Rollout, probes []nodeProbe, res *preflightResult) string {
	spec := &patchPlan.Spec
	if spec.Provisioner != nil && spec.Provisioner.Key() == "" {
		res.fail(reasonProvisioner, "spec.provisioner sets no provisioner; set exactly one key, e.g. karpenter")
	}
	for name, g := range spec.Groups {
		if g.Provisioner != nil && g.Provisioner.Key() == "" {
			res.fail(reasonProvisioner, "groups.%s.provisioner sets no provisioner; set exactly one key, e.g. karpenter", name)
		}
	}
	key, managed, inPlace := managedNodes(patchPlan, rollout)
	if key == "" {
		return ""
	}
	prov := r.Provisioners[key]
	if prov == nil {
		res.fail(reasonProvisioner, "provisioner %q is not available in this operator", key)
		return ""
	}
	if r.ImagePublisher == nil || r.ImagePublisher.ClusterName == "" {
		res.fail(reasonProvisioner, "%s groups need the image publisher; enable imagePublisher.aws and set its clusterName", key)
	}
	t := spec.Target
	// An omitted installer is fine: the nodes are checked to be AWS instances below.
	if !t.UsesFactory() || (t.Installer != "" && t.Installer != "aws") || ptr.Deref(t.SecureBoot, false) || t.KubernetesVersion != "" {
		res.fail(reasonProvisioner, "%s groups need target.source factory and, if set, installer aws, without secureBoot or kubernetesVersion", key)
	}
	var notAWS []string
	schematics := map[string]bool{}
	for i := range managed {
		if !strings.HasPrefix(managed[i].Spec.ProviderID, "aws://") {
			notAWS = append(notAWS, managed[i].Name)
		}
		for _, p := range probes {
			if p.node == managed[i].Name {
				schematics[p.schematicID] = true
			}
		}
	}
	if len(notAWS) > 0 {
		res.fail(reasonProvisioner, "node(s) of %s groups are not AWS instances (providerID): %s", key, truncatedList(notAWS, preflightMaxNamesInMessages))
	}
	schematic := t.SchematicID
	if schematic == "" && len(schematics) == 1 {
		for s := range schematics {
			schematic = s
		}
	}
	if schematic == "" {
		res.fail(reasonProvisioner, "the nodes of %s groups report %d different schematics; one image is published per plan, set target.schematicID", key, len(schematics))
	}
	if err := prov.Preflight(ctx, patchPlan.HoldOwner(), managed, inPlace); err != nil {
		res.fail(reasonProvisioner, "%v", err)
	}
	res.pass("%s groups: %d node(s) replaced with schematic %s", key, len(managed), schematic)
	return schematic
}

// replacedEarly completes a job of a provisioner group whose node was replaced before it was
// released (spot interruption, expiry, deletion). It reports whether the job was handled.
func (r *PatchJobReconciler) replacedEarly(ctx context.Context, patchJob *patchv1alpha1.PatchJob) (bool, ctrl.Result, error) {
	switch patchJob.Status.Phase {
	case "", patchv1alpha1.PatchJobPhaseHealthGate, patchv1alpha1.PatchJobPhasePreNodeHooks:
	default:
		return false, ctrl.Result{}, nil
	}
	patchPlan, err := r.getPatchPlan(ctx, patchJob)
	if err != nil {
		return false, ctrl.Result{}, nil // the phase handler reports it
	}
	prov := r.Provisioners[patchPlan.ProvisionerFor(patchJob.Spec.Group)]
	if prov == nil {
		return false, ctrl.Result{}, nil
	}
	state, err := prov.State(ctx, patchJob.Spec.NodeName, types.UID(patchJob.Status.NodeUID))
	if err != nil || state != provisioner.Gone {
		return false, ctrl.Result{}, nil
	}
	res, err := r.finishNode(ctx, patchJob.DeepCopy(), patchJob, patchv1alpha1.PatchJobPhaseCompleted, "node replaced outside the plan")
	return true, res, err
}

// nextAfterHealthGate is where a node goes after the health gate and its preNode hooks: released
// for replacement in a provisioner group, else drained.
func nextAfterHealthGate(patchPlan *patchv1alpha1.PatchPlan, patchJob *patchv1alpha1.PatchJob) patchv1alpha1.PatchJobPhase {
	if patchPlan.ProvisionerFor(patchJob.Spec.Group) != "" {
		return patchv1alpha1.PatchJobPhaseReleasing
	}
	return patchv1alpha1.PatchJobPhasePending
}

// jobProvisioner returns the plan and provisioner of a job in a provisioner group.
func (r *PatchJobReconciler) jobProvisioner(ctx context.Context, patchJob *patchv1alpha1.PatchJob) (*patchv1alpha1.PatchPlan, provisioner.Provisioner, error) {
	patchPlan, err := r.getPatchPlan(ctx, patchJob)
	if err != nil {
		return nil, nil, err
	}
	key := patchPlan.ProvisionerFor(patchJob.Spec.Group)
	prov := r.Provisioners[key]
	if prov == nil {
		return nil, nil, fmt.Errorf("provisioner %q of group %s is not configured", key, patchJob.Spec.Group)
	}
	return patchPlan, prov, nil
}

// releaseNode removes the plan's hold from the node inside a maintenance window, so the
// provisioner replaces it. A node held by someone else waits until replaceTimeout.
func (r *PatchJobReconciler) releaseNode(ctx context.Context, patchJob *patchv1alpha1.PatchJob) (ctrl.Result, error) {
	original := patchJob.DeepCopy()
	patchPlan, prov, err := r.jobProvisioner(ctx, patchJob)
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to get provisioner", err)
	}
	if ok, why := maintenance.IsInMaintenanceWindow(patchPlan.Spec.Maintenance, time.Now()); !ok {
		patchJob.Status.Message = "waiting for maintenance window: " + why
		return ctrl.Result{RequeueAfter: requeueWhenPaused}, r.patchStatus(ctx, original, patchJob)
	}
	if patchJob.Status.ReleaseTime == nil {
		patchJob.Status.ReleaseTime = &metav1.Time{Time: time.Now()}
	}

	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: patchJob.Spec.NodeName}, &node); apierrors.IsNotFound(err) || (err == nil && patchJob.Status.NodeUID != "" && string(node.UID) != patchJob.Status.NodeUID) {
		return r.finishNode(ctx, original, patchJob, patchv1alpha1.PatchJobPhaseCompleted, "node replaced outside the plan")
	} else if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to get node", err)
	}

	err = prov.Unhold(ctx, patchPlan.HoldOwner(), []corev1.Node{node})
	if errors.Is(err, provisioner.ErrForeignHold) {
		timeout := patchPlan.ReplaceTimeoutFor(patchJob.Spec.Group)
		if time.Since(patchJob.Status.ReleaseTime.Time) > timeout {
			return r.failJob(ctx, original, patchJob, "node not released", fmt.Errorf("%w after %s", err, timeout))
		}
		patchJob.Status.Message = "waiting for a foreign hold to be removed: " + err.Error()
		return ctrl.Result{RequeueAfter: requeueForReplacement}, r.patchStatus(ctx, original, patchJob)
	}
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to release node", err)
	}

	patchJob.Status.Phase = patchv1alpha1.PatchJobPhaseWaitingForReplacement
	patchJob.Status.Message = "released, waiting for the node to be replaced"
	recordEvent(r.Recorder, patchJob, corev1.EventTypeNormal, "NodeReleased", "node %s released for replacement", patchJob.Spec.NodeName)
	return ctrl.Result{RequeueAfter: requeueForReplacement}, r.patchStatus(ctx, original, patchJob)
}

// waitForReplacement waits until the released node is gone. After replaceTimeout a node the
// provisioner has not started on is held again before the job fails.
func (r *PatchJobReconciler) waitForReplacement(ctx context.Context, patchJob *patchv1alpha1.PatchJob) (ctrl.Result, error) {
	original := patchJob.DeepCopy()
	patchPlan, prov, err := r.jobProvisioner(ctx, patchJob)
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to get provisioner", err)
	}
	state, err := prov.State(ctx, patchJob.Spec.NodeName, types.UID(patchJob.Status.NodeUID))
	if err != nil {
		return r.retryOrFail(ctx, original, patchJob, "failed to get replacement state", err)
	}
	if state == provisioner.Gone {
		return r.finishNode(ctx, original, patchJob, patchv1alpha1.PatchJobPhaseCompleted, "node replaced")
	}

	if patchJob.Status.ReleaseTime == nil {
		patchJob.Status.ReleaseTime = &metav1.Time{Time: time.Now()}
	}
	timeout := patchPlan.ReplaceTimeoutFor(patchJob.Spec.Group)
	if time.Since(patchJob.Status.ReleaseTime.Time) > timeout {
		if state == provisioner.Waiting {
			var node corev1.Node
			if err := r.Get(ctx, types.NamespacedName{Name: patchJob.Spec.NodeName}, &node); err != nil {
				return r.retryOrFail(ctx, original, patchJob, "failed to get node", err)
			}
			if _, err := prov.Hold(ctx, patchPlan.HoldOwner(), []corev1.Node{node}); err != nil {
				return r.retryOrFail(ctx, original, patchJob, "failed to hold node again", err)
			}
		}
		return r.failJob(ctx, original, patchJob, "node was not replaced", fmt.Errorf("still %s after %s", state, timeout))
	}
	patchJob.Status.Message = fmt.Sprintf("released, waiting for the node to be replaced (%s)", state)
	return ctrl.Result{RequeueAfter: requeueForReplacement}, r.patchStatus(ctx, original, patchJob)
}
