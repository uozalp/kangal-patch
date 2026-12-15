package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kangalpatchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
	"github.com/uozalp/kangal-patch/controllers"
	"github.com/uozalp/kangal-patch/internal/provisioner"
	"github.com/uozalp/kangal-patch/internal/release"
	"github.com/uozalp/kangal-patch/internal/slack"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(kangalpatchv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool
	var slackChannelID, slackApprovers string
	var slackRequired int
	var hookNamespaces string
	var publisher controllers.ImagePublisher
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&slackChannelID, "slack-channel-id", "", "Slack channel that release approvals are posted to. The bot and app tokens come from SLACK_BOT_TOKEN and SLACK_APP_TOKEN.")
	flag.StringVar(&slackApprovers, "slack-approvers", "", "Comma-separated Slack user IDs allowed to approve or reject releases.")
	flag.IntVar(&slackRequired, "slack-required-approvals", 1, "Number of approvals a release needs.")
	flag.StringVar(&hookNamespaces, "hook-namespaces", "", "Comma-separated namespaces hook Jobs may run in; a hook names one of them with its namespace field, which may only be omitted when there is exactly one. Empty means hooks are rejected.")
	flag.StringVar(&publisher.Image, "image-publisher-image", "", "Operator image the image publish Job runs; empty disables provisioner (Karpenter) groups.")
	flag.StringVar(&publisher.ServiceAccount, "image-publisher-service-account", "", "ServiceAccount of the image publish Job, in the operator namespace, with the AWS role.")
	flag.StringVar(&publisher.CredentialsSecret, "image-publisher-credentials-secret", "", "Secret in the operator namespace with AWS credentials for the image publish Job (keys access_key, secret_key, session_token); empty uses the ServiceAccount (IRSA, Pod Identity).")
	flag.StringVar(&publisher.Region, "image-publisher-region", "", "AWS region images are published in.")
	flag.StringVar(&publisher.ClusterName, "image-publisher-cluster-name", "", "Cluster name written as the kangalpatch.ozalp.dk/cluster tag on every published image.")
	flag.StringVar(&publisher.Bucket, "image-publisher-bucket", "", "S3 bucket the raw disk image is staged in.")
	flag.DurationVar(&publisher.Timeout, "image-publisher-timeout", time.Hour, "How long the image publish Job may run.")
	opts := zap.Options{
		Development: false,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	operatorNamespace := os.Getenv("POD_NAMESPACE")
	if operatorNamespace == "" {
		operatorNamespace = "default"
	}

	hookNamespaceList, err := parseHookNamespaces(hookNamespaces)
	if err != nil {
		setupLog.Error(err, "invalid --hook-namespaces")
		os.Exit(1)
	}

	// Hook Jobs are only cached, and only watched, in the hook namespaces; none means no hooks.
	cacheByObject := map[client.Object]cache.ByObject{
		&coordinationv1.Lease{}: {Namespaces: map[string]cache.Config{operatorNamespace: {}}},
	}
	jobNamespaces := map[string]cache.Config{}
	for _, ns := range hookNamespaceList {
		jobNamespaces[ns] = cache.Config{}
	}
	var imagePublisher *controllers.ImagePublisher
	if publisher.Image != "" {
		imagePublisher = &publisher
		jobNamespaces[operatorNamespace] = cache.Config{} // image publish Jobs
	}
	if len(jobNamespaces) > 0 {
		cacheByObject[&batchv1.Job{}] = cache.ByObject{Namespaces: jobNamespaces}
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		// Leases are only used in the operator namespace and must not be cached cluster-wide (node heartbeats).
		Cache: cache.Options{ByObject: cacheByObject},
		// Secrets, the kube-proxy DaemonSet, per-node Pod lists (server-side spec.nodeName selector) and PersistentVolumes
		// (RBAC grants only get) bypass the cache so it holds no cluster-wide Pods/Secrets and never waits on a PV informer.
		Client:                        client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}, &appsv1.DaemonSet{}, &corev1.Pod{}, &corev1.PersistentVolume{}}}},
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                enableLeaderElection,
		LeaderElectionID:              "kangalpatch.ozalp.dk",
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	discoveryClient, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to create discovery client")
		os.Exit(1)
	}

	// NodePools and EC2NodeClasses are read uncached as unstructured, so Karpenter need not be installed.
	provisioners := map[string]provisioner.Provisioner{
		kangalpatchv1alpha1.ProvisionerKarpenter: &provisioner.Karpenter{Client: mgr.GetClient()},
	}

	slackCfg := slack.Config{
		BotToken:  os.Getenv("SLACK_BOT_TOKEN"),
		AppToken:  os.Getenv("SLACK_APP_TOKEN"),
		ChannelID: slackChannelID,
		Approvers: slack.ParseApprovers(slackApprovers),
		Required:  slackRequired,
	}
	planReconciler := &controllers.PatchPlanReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		Namespace:      operatorNamespace,
		HookNamespaces: hookNamespaceList,
		Discovery:      discoveryClient,
		Releases:       &release.Fetcher{HTTPClient: &http.Client{Timeout: 30 * time.Second}},
		APIReader:      mgr.GetAPIReader(),
		Recorder:       mgr.GetEventRecorder("kangal-patch"),
		Provisioners:   provisioners,
		ImagePublisher: imagePublisher,
	}
	if slackCfg.Set() {
		if err := slackCfg.Validate(); err != nil {
			// Plans that enable Slack approval report this in their status; the operator keeps running.
			planReconciler.SlackErr = err
			setupLog.Error(err, "invalid Slack configuration, Slack approval is disabled")
		} else {
			slackClient := slack.NewClient(slackCfg)
			planReconciler.Slack = slackClient
			if err := mgr.Add(&slack.Listener{Config: slackCfg, Slack: slackClient, Reader: mgr.GetAPIReader(), Writer: mgr.GetClient()}); err != nil {
				setupLog.Error(err, "unable to add the Slack listener")
				os.Exit(1)
			}
		}
	}

	if err = planReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PatchPlan")
		os.Exit(1)
	}

	if err = (&controllers.PatchJobReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		Namespace:      operatorNamespace,
		HookNamespaces: hookNamespaceList,
		APIReader:      mgr.GetAPIReader(),
		Recorder:       mgr.GetEventRecorder("kangal-patch"),
		Provisioners:   provisioners,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PatchJob")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// parseHookNamespaces splits the --hook-namespaces value and rejects names that are not valid
// namespace names.
func parseHookNamespaces(value string) ([]string, error) {
	var namespaces []string
	for _, ns := range strings.Split(value, ",") {
		if ns = strings.TrimSpace(ns); ns == "" {
			continue
		}
		if msgs := validation.IsDNS1123Label(ns); len(msgs) > 0 {
			return nil, fmt.Errorf("%q is not a valid namespace name: %s", ns, strings.Join(msgs, "; "))
		}
		namespaces = append(namespaces, ns)
	}
	return namespaces, nil
}
