/*
Copyright 2021 Syntasso.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	uberzap "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/yaml"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/syntasso/kratix/internal/ptr"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	controllercfg "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kratixWebhook "github.com/syntasso/kratix/internal/webhook/v1alpha1"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	platformv1 "github.com/syntasso/kratix/api/v1"
	platformv1alpha1 "github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/internal/controller"
	"github.com/syntasso/kratix/internal/logging"
	"github.com/syntasso/kratix/internal/telemetry"
	"github.com/syntasso/kratix/lib/fetchers"
	gitutil "github.com/syntasso/kratix/util/git"
	//+kubebuilder:scaffold:imports
)

var setupLog = ctrl.Log.WithName("setup")

func init() {
	utilruntime.Must(platformv1alpha1.AddToScheme(scheme.Scheme))
	utilruntime.Must(platformv1.AddToScheme(scheme.Scheme))
	//+kubebuilder:scaffold:scheme
}

type KratixConfig struct {
	Workflows                        Workflows                     `json:"workflows"`
	NumberOfJobsToKeep               int                           `json:"numberOfJobsToKeep,omitempty"`
	ControllerLeaderElection         *LeaderElectionConfig         `json:"controllerLeaderElection,omitempty"`
	SelectiveCache                   bool                          `json:"selectiveCache,omitempty"`
	ReconciliationInterval           *metav1.Duration              `json:"reconciliationInterval,omitempty"`
	StateStoreReconciliationInterval *metav1.Duration              `json:"stateStoreReconciliationInterval,omitempty"`
	Telemetry                        *telemetry.Config             `json:"telemetry,omitempty"`
	Logging                          *LoggingConfig                `json:"logging,omitempty"`
	ResourceBindingVersionStrategy   ResourceBindingDefaultVersion `json:"resourceBindingVersionStrategy,omitempty"`
	Git                              *GitConfig                    `json:"git,omitempty"`
	FeatureFlags                     *FeatureFlags                 `json:"featureFlags,omitempty"`
}

// FeatureFlags opts in to features that are off by default. Flags are read once
// at startup, so toggling one requires restarting the controller manager.
type FeatureFlags struct {
	// DryRun starts the DryRun controller, which previews the output of a
	// Promise's workflows without scheduling to a real Destination.
	DryRun bool `json:"dryRun,omitempty"`
	// PromiseAggregationRoles writes <promise>-promise-view and <promise>-promise-edit ClusterRoles for each
	// Promise API, labelled kratix.io/aggregate-to-view and kratix.io/aggregate-to-edit for aggregation.
	PromiseAggregationRoles bool `json:"promiseAggregationRoles,omitempty"`
}

// ResourceBindingDefaultVersion controls the version strategy for ResourceBindings.
// "floating" sets spec.version to "latest"; "pinned" sets it to the current PromiseRevision version.
// Defaults to "floating" when not set.
type ResourceBindingDefaultVersion string

const (
	ResourceBindingDefaultVersionFloating ResourceBindingDefaultVersion = "floating"
	ResourceBindingDefaultVersionPinned   ResourceBindingDefaultVersion = "pinned"
)

type LoggingConfig struct {
	Structured *bool   `json:"structured,omitempty"`
	Level      *string `json:"level,omitempty"`
}

type GitConfig struct {
	MinimumFetchInterval *metav1.Duration `json:"minimumFetchInterval,omitempty"`
}

type Workflows struct {
	DefaultContainerSecurityContext corev1.SecurityContext       `json:"defaultContainerSecurityContext"`
	DefaultImagePullPolicy          corev1.PullPolicy            `json:"defaultImagePullPolicy,omitempty"`
	DefaultContainerResources       *corev1.ResourceRequirements `json:"defaultContainerResources,omitempty"`
	JobOptions                      JobOptions                   `json:"jobOptions,omitempty"`
	ReconcileAfterFailure           *bool                        `json:"reconcileAfterFailure,omitempty"`
	// ResourcePipelineNamespace runs every resource workflow in this namespace unless the
	// Promise sets its own. Empty keeps each resource workflow in its request's namespace.
	// The namespace must already exist; Kratix does not create it.
	ResourcePipelineNamespace string `json:"resourcePipelineNamespace,omitempty"`
}

type JobOptions struct {
	DefaultBackoffLimit            *int32 `json:"defaultBackoffLimit,omitempty"`
	DefaultTTLSecondsAfterFinished *int32 `json:"defaultTTLSecondsAfterFinished,omitempty"`
	PodTTLSecondsAfterFinished     *int32 `json:"podTTLSecondsAfterFinished,omitempty"`
}

// LeaderElectionConfig duration default can be found in:
// https://github.com/kubernetes-sigs/controller-runtime/blob/561fa39c550f458eb6fb81bf70b9c02a190ec7bc/pkg/manager/manager.go#L210-L221
type LeaderElectionConfig struct {
	LeaseDuration *metav1.Duration `json:"leaseDuration,omitempty"`
	RenewDeadline *metav1.Duration `json:"renewDeadline,omitempty"`
	RetryPeriod   *metav1.Duration `json:"retryPeriod,omitempty"`
}

var metricsAddr string
var probeAddr string
var secureMetrics bool
var pprofAddr string
var enableLeaderElection bool
var kubeAPIQPS float64
var kubeAPIBurst int

// wrapConfigWithOTel wraps the Kubernetes REST config's HTTP transport with OpenTelemetry
// instrumentation to automatically trace all Kubernetes API calls.
// applyKubeAPIRateLimits overrides client-go's default QPS/Burst on the
// supplied rest.Config. Pass-through when the corresponding flag is 0 so the
// upstream defaults (20/30) remain in force.
func applyKubeAPIRateLimits(cfg *rest.Config) {
	if kubeAPIQPS > 0 {
		cfg.QPS = float32(kubeAPIQPS)
	}
	if kubeAPIBurst > 0 {
		cfg.Burst = kubeAPIBurst
	}
}

func wrapConfigWithOTel(config *rest.Config) *rest.Config {
	config.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return otelhttp.NewTransport(rt,
			otelhttp.WithSpanNameFormatter(func(operation string, r *http.Request) string {
				return fmt.Sprintf("k8s %s %s", r.Method, r.URL.Path)
			}),
			otelhttp.WithFilter(func(r *http.Request) bool {
				// Only trace Kratix API calls - filter out all other Kubernetes API operations
				return strings.Contains(r.URL.Path, "/apis/platform.kratix.io/")
			}),
		)
	})
	return config
}

//nolint:funlen // main wires controllers and webhooks; splitting would obscure the startup flow.
func main() {
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&pprofAddr, "pprof-bind-address", ":8082", "The address the pprof endpoint binds to.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.Float64Var(&kubeAPIQPS, "kube-api-qps", 0,
		"Sustained queries-per-second for outbound Kubernetes API calls. "+
			"0 means use client-go's default (20). Raise for clusters with many resource requests "+
			"or controllers that issue several writes per reconcile.")
	flag.IntVar(&kubeAPIBurst, "kube-api-burst", 0,
		"Burst capacity for outbound Kubernetes API calls. "+
			"0 means use client-go's default (30). Should be at least 2x kube-api-qps.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctx, cancelManagerCtxFunc := context.WithCancel(context.Background())
	defer cancelManagerCtxFunc()

	prefix := os.Getenv("KRATIX_LOGGER_PREFIX")
	if prefix != "" {
		ctrl.Log = ctrl.Log.WithName(prefix)
	}
	setupLog = ctrl.Log.WithName("setup")

	kClientConfig := wrapConfigWithOTel(ctrl.GetConfigOrDie())
	applyKubeAPIRateLimits(kClientConfig)
	kClient, err := client.New(kClientConfig, client.Options{})
	if err != nil {
		panic(err)
	}

	kratixConfig, err := readKratixConfig(setupLog, kClient)
	if err != nil {
		panic(err)
	}

	// Reconfigure logging based on the Kratix config.
	configureLoggerFromConfig(&opts, kratixConfig, setupLog)
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts), func(o *zap.Options) {
		o.TimeEncoder = zapcore.TimeEncoderOfLayout("2006-01-02T15:04:05Z07:00")
	}))
	if prefix != "" {
		ctrl.Log = ctrl.Log.WithName(prefix)
	}
	setupLog = ctrl.Log.WithName("setup")
	setupLog.Info("logging configured from Kratix config", "structured", !opts.Development, "developmentMode", opts.Development, "level", opts.Level)

	if kratixConfig != nil {
		platformv1alpha1.DefaultUserProvidedContainersSecurityContext = &kratixConfig.Workflows.DefaultContainerSecurityContext
		platformv1alpha1.DefaultImagePullPolicy = kratixConfig.Workflows.DefaultImagePullPolicy
		if kratixConfig.Workflows.JobOptions.DefaultBackoffLimit != nil {
			platformv1alpha1.DefaultJobBackoffLimit = kratixConfig.Workflows.JobOptions.DefaultBackoffLimit
		}
		if kratixConfig.Workflows.DefaultContainerResources != nil {
			platformv1alpha1.DefaultResourceRequirements = kratixConfig.Workflows.DefaultContainerResources
		}
	}
	platformv1alpha1.KratixConfigJobTTLSecondsAfterFinished = getKratixConfigJobTTLSecondsAfterFinished(kratixConfig)
	platformv1alpha1.DefaultResourcePipelineNamespace = getResourcePipelineNamespace(kratixConfig)

	podTTLAfterFinished := getPodTTLAfterFinished(kratixConfig)
	resourceBindingDefaultVersion := getResourceBindingDefaultVersion(kratixConfig)
	setupLog.Info("resource binding default version strategy configured", "defaultVersion", resourceBindingDefaultVersion)
	dryRunFeatureEnabled := dryRunEnabled(kratixConfig)
	setupLog.Info("dry run feature flag configured", "enabled", dryRunFeatureEnabled)

	telemetryShutdown := func(context.Context) error { return nil }
	if shutdown, err := telemetry.SetupTracerProvider(context.Background(), ctrl.Log.WithName("telemetry"), "kratix-controller-manager", telemetryConfigFromKratixConfig(kratixConfig)); err != nil {
		setupLog.Error(err, "failed to configure OpenTelemetry tracing")
	} else {
		telemetryShutdown = shutdown
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := telemetryShutdown(shutdownCtx); err != nil {
				setupLog.Error(err, "failed to shutdown OpenTelemetry tracing")
			}
		}()
	}

	config := wrapConfigWithOTel(ctrl.GetConfigOrDie())
	applyKubeAPIRateLimits(config)
	apiextensionsClient := clientset.NewForConfigOrDie(config)
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
	}
	webhookServer := webhook.NewServer(webhook.Options{
		Port: 9443,
	})

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.19.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization

		// TODO(user): If CertDir, CertName, and KeyName are not specified, controller-runtime will automatically
		// generate self-signed certificates for the metrics server. While convenient for development and testing,
		// this setup is not recommended for production.
	}

	mgrOptions := ctrl.Options{
		Scheme:                 scheme.Scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		PprofBindAddress:       pprofAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "2743c979.kratix.io",
		Controller: controllercfg.Controller{
			SkipNameValidation: ptr.True(),
		},
	}

	if kratixConfig != nil && kratixConfig.ControllerLeaderElection != nil {
		setLeaderElectConfig(&mgrOptions, kratixConfig)
	}

	setupLog.Info("Filtering Job informer cache to Kratix-managed Jobs only")
	mgrOptions.Cache.ByObject = map[client.Object]cache.ByObject{
		&batchv1.Job{}: {Label: jobCacheSelector()},
	}

	if kratixConfig != nil && kratixConfig.SelectiveCache {
		setupLog.Info("Building selective cache for Secrets to limit memory usage; Please ensure Secrets used by kratix are created with label: app.kubernetes.io/part-of=kratix.")
		kratixLabel, labelErr := labels.NewRequirement("app.kubernetes.io/part-of", selection.Equals, []string{"kratix"})
		if labelErr != nil {
			setupLog.Error(labelErr, "unable to create a label filter")
			os.Exit(1)
		}
		kratixSelector := labels.NewSelector().Add(*kratixLabel)
		mgrOptions.Cache.ByObject[&corev1.Secret{}] = cache.ByObject{Label: kratixSelector}
	}

	mgr, err := ctrl.NewManager(config, mgrOptions)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	repositoryCache := controller.NewRepositoryCache(
		controller.WithGitMinimumFetchInterval(getGitMinimumFetchInterval(kratixConfig)),
	)

	scheduler := controller.Scheduler{
		Client:        mgr.GetClient(),
		Log:           ctrl.Log.WithName("controllers").WithName("Scheduler"),
		EventRecorder: mgr.GetEventRecorder("Scheduler"),
	}

	if err = (&controller.PromiseReconciler{
		ApiextensionsClient:            apiextensionsClient.ApiextensionsV1(),
		Client:                         mgr.GetClient(),
		APIReader:                      mgr.GetAPIReader(),
		Log:                            ctrl.Log.WithName("controllers").WithName("Promise"),
		Manager:                        mgr,
		Scheme:                         mgr.GetScheme(),
		NumberOfJobsToKeep:             getNumJobsToKeep(kratixConfig),
		ReconciliationInterval:         getRegularReconciliationInterval(kratixConfig),
		ReconcileAfterFailure:          getReconcileAfterFailure(kratixConfig),
		EventRecorder:                  mgr.GetEventRecorder("PromiseController"),
		ResourceBindingPinned:          resourceBindingDefaultVersion == ResourceBindingDefaultVersionPinned,
		DryRunEnabled:                  dryRunFeatureEnabled,
		PromiseAggregationRolesEnabled: promiseAggregationRolesEnabled(kratixConfig),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Promise")
		os.Exit(1)
	}
	if podTTLAfterFinished != nil {
		if err = (&controller.WorkflowJobPodCleanupReconciler{
			Client:              mgr.GetClient(),
			Log:                 ctrl.Log.WithName("controllers").WithName("WorkflowJobPodCleanup"),
			PodTTLAfterFinished: *podTTLAfterFinished,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "WorkflowJobPodCleanup")
			os.Exit(1)
		}
	}
	if err = (&controller.WorkReconciler{
		Client:        mgr.GetClient(),
		APIReader:     mgr.GetAPIReader(),
		Log:           ctrl.Log.WithName("controllers").WithName("Work"),
		Scheduler:     &scheduler,
		EventRecorder: mgr.GetEventRecorder("WorkController"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Work")
		os.Exit(1)
	}

	if err = (&controller.DestinationReconciler{
		Client:          mgr.GetClient(),
		Scheduler:       &scheduler,
		Log:             ctrl.Log.WithName("controllers").WithName("DestinationController"),
		EventRecorder:   mgr.GetEventRecorder("DestinationController"),
		RepositoryCache: repositoryCache,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Destination")
		os.Exit(1)
	}

	if err = kratixWebhook.SetupPromiseWebhookWithManager(mgr, apiextensionsClient, mgr.GetClient()); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Promise")
		os.Exit(1)
	}
	if err = (&controller.PromiseReleaseReconciler{
		Log:            ctrl.Log.WithName("controllers").WithName("PromiseReleaseController"),
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		PromiseFetcher: &fetchers.URLFetcher{},
		EventRecorder:  mgr.GetEventRecorder("PromiseReleaseController"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PromiseRelease")
		os.Exit(1)
	}
	if err = kratixWebhook.SetupPromiseReleaseWebhookWithManager(mgr, mgr.GetClient(), &fetchers.URLFetcher{}); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "PromiseRelease")
		os.Exit(1)
	}
	if err = (&controller.HealthRecordReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Log:           ctrl.Log.WithName("controllers").WithName("HealthRecordController"),
		EventRecorder: mgr.GetEventRecorder("HealthRecordController"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "HealthRecord")
		os.Exit(1)
	}
	if err = kratixWebhook.SetupDestinationWebhookWithManager(mgr, mgr.GetClient()); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "Destination")
		os.Exit(1)
	}
	if err = (&controller.BucketStateStoreReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		Log:             ctrl.Log.WithName("controllers").WithName("BucketStateStoreController"),
		EventRecorder:   mgr.GetEventRecorder("BucketStateStoreController"),
		RepositoryCache: repositoryCache,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "BucketStateStore")
		os.Exit(1)
	}

	if err := (&controller.GitStateStoreReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		Log:             ctrl.Log.WithName("controllers").WithName("GitStateStore"),
		EventRecorder:   mgr.GetEventRecorder("GitStateStoreController"),
		RepositoryCache: repositoryCache,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GitStateStore")
		os.Exit(1)
	}
	if err = (&controller.WorkPlacementReconciler{
		Client:                           mgr.GetClient(),
		APIReader:                        mgr.GetAPIReader(),
		Log:                              ctrl.Log.WithName("controllers").WithName("WorkPlacementController"),
		VersionCache:                     make(map[string]string),
		RepositoryCache:                  repositoryCache,
		EventRecorder:                    mgr.GetEventRecorder("WorkPlacementController"),
		StateStoreReconciliationInterval: getStateStoreReconciliationInterval(kratixConfig),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "WorkPlacement")
		os.Exit(1)
	}
	if err = kratixWebhook.SetupBucketStateStoreWebhookWithManager(mgr, mgr.GetClient()); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "BucketStateStore")
		os.Exit(1)
	}
	if err = kratixWebhook.SetupGitStateStoreWebhookWithManager(mgr, mgr.GetClient()); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "GitStateStore")
		os.Exit(1)
	}
	if err := (&controller.PromiseRevisionReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PromiseRevision")
		os.Exit(1)
	}
	if err := (&controller.ResourceBindingReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Log:    ctrl.Log.WithName("controllers").WithName("ResourceBindingController"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ResourceBinding")
		os.Exit(1)
	}
	if err := kratixWebhook.SetupPromiseRevisionWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "PromiseRevision")
		os.Exit(1)
	}
	if err := kratixWebhook.SetupDryRunWebhookWithManager(mgr, dryRunFeatureEnabled); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "DryRun")
		os.Exit(1)
	}

	if dryRunFeatureEnabled {
		if err := (&controller.DryRunReconciler{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Scheme:    mgr.GetScheme(),
			Log:       ctrl.Log.WithName("controllers").WithName("DryRunController"),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "DryRun")
			os.Exit(1)
		}
	}

	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
		setupLog.Error(err, "unable to set up webhook ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	err = mgr.Start(ctx)
	setupLog.Info("manager stopped")
	if err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
	setupLog.Info("shutting down")
	os.Exit(0)
}

const numJobsToKeepDefault = 5

func readKratixConfig(logger logr.Logger, kClient client.Client) (*KratixConfig, error) {
	cm := &corev1.ConfigMap{}
	err := kClient.Get(context.Background(), client.ObjectKey{Namespace: "kratix-platform-system", Name: "kratix"}, cm)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("kratix-platform-system/kratix ConfigMap not found, using default config")
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get kratix-platform-system/kratix configmap: %w", err)
	}

	logger.Info("kratix-platform-system/kratix ConfigMap found")
	config, exists := cm.Data["config"]
	if !exists {
		return nil, fmt.Errorf("configmap kratix-platform-system/kratix does not contain a 'config' key")
	}

	kratixConfig := &KratixConfig{}
	err = yaml.Unmarshal([]byte(config), kratixConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal ConfigMap kratix-platform-system/kratix into Kratix config: %w", err)
	}

	warnIfDeprecatedPromiseUpgradeFlagConfigured(logger, config)

	logger.Info("Kratix config loaded", "config", kratixConfig)

	return kratixConfig, nil
}

func warnIfDeprecatedPromiseUpgradeFlagConfigured(logger logr.Logger, config string) {
	rawConfig := map[string]any{}
	if err := yaml.Unmarshal([]byte(config), &rawConfig); err != nil {
		return
	}

	featureFlags, ok := rawConfig["featureFlags"].(map[string]any)
	if !ok {
		return
	}

	if _, ok := featureFlags["promiseUpgrade"]; !ok {
		return
	}

	logging.Warn(logger, "featureFlags.promiseUpgrade is deprecated and ignored; Promise Revisions and Resource Bindings are always enabled")
}

func getNumJobsToKeep(kratixConfig *KratixConfig) int {
	if kratixConfig == nil || kratixConfig.NumberOfJobsToKeep == 0 {
		return numJobsToKeepDefault
	}
	if kratixConfig.NumberOfJobsToKeep < 1 {
		setupLog.Error(fmt.Errorf("invalid Kratix Config"),
			"numberOfJobsToKeep cannot be less than one; set to default value",
			"numberOfJobsToKeep", kratixConfig.NumberOfJobsToKeep)
		return numJobsToKeepDefault
	}
	return kratixConfig.NumberOfJobsToKeep
}

func getPodTTLAfterFinished(kratixConfig *KratixConfig) *time.Duration {
	if kratixConfig == nil || kratixConfig.Workflows.JobOptions.PodTTLSecondsAfterFinished == nil {
		return nil
	}

	podTTLSecondsAfterFinished := *kratixConfig.Workflows.JobOptions.PodTTLSecondsAfterFinished
	if podTTLSecondsAfterFinished <= 0 {
		setupLog.Error(fmt.Errorf("invalid Kratix Config"),
			"workflows.jobOptions.podTTLSecondsAfterFinished must be greater than zero; value ignored",
			"podTTLSecondsAfterFinished", podTTLSecondsAfterFinished)
		return nil
	}

	ttl := time.Duration(podTTLSecondsAfterFinished) * time.Second
	return &ttl
}

func getKratixConfigJobTTLSecondsAfterFinished(kratixConfig *KratixConfig) *int32 {
	if kratixConfig == nil || kratixConfig.Workflows.JobOptions.DefaultTTLSecondsAfterFinished == nil {
		return nil
	}

	configuredTTLSecondsAfterFinished := *kratixConfig.Workflows.JobOptions.DefaultTTLSecondsAfterFinished
	if configuredTTLSecondsAfterFinished < platformv1alpha1.MinimumJobTTLSecondsAfterFinished {
		logging.Warn(setupLog,
			"workflows.jobOptions.defaultTTLSecondsAfterFinished is below the minimum; using the minimum",
			"configuredTTLSecondsAfterFinished", configuredTTLSecondsAfterFinished,
			"minimumTTLSecondsAfterFinished", platformv1alpha1.MinimumJobTTLSecondsAfterFinished,
		)
		return ptr.To(platformv1alpha1.MinimumJobTTLSecondsAfterFinished)
	}

	return &configuredTTLSecondsAfterFinished
}

// promiseAggregationRolesEnabled reports whether featureFlags.promiseAggregationRoles is set. Off unless the
// Kratix ConfigMap explicitly opts in.
func promiseAggregationRolesEnabled(kratixConfig *KratixConfig) bool {
	return kratixConfig != nil && kratixConfig.FeatureFlags != nil && kratixConfig.FeatureFlags.PromiseAggregationRoles
}

// dryRunEnabled reports whether featureFlags.dryRun is set. Off unless the
// Kratix ConfigMap explicitly opts in.
func dryRunEnabled(kratixConfig *KratixConfig) bool {
	return kratixConfig != nil && kratixConfig.FeatureFlags != nil && kratixConfig.FeatureFlags.DryRun
}

func getResourceBindingDefaultVersion(kratixConfig *KratixConfig) ResourceBindingDefaultVersion {
	if kratixConfig == nil || kratixConfig.ResourceBindingVersionStrategy == "" {
		return ResourceBindingDefaultVersionFloating
	}
	v := kratixConfig.ResourceBindingVersionStrategy
	if v != ResourceBindingDefaultVersionFloating && v != ResourceBindingDefaultVersionPinned {
		setupLog.Error(fmt.Errorf("invalid Kratix Config"),
			"resourceBindingVersionStrategy must be 'floating' or 'pinned'; defaulting to 'floating'",
			"resourceBindingVersionStrategy", v)
		return ResourceBindingDefaultVersionFloating
	}
	return v
}

func getGitMinimumFetchInterval(kratixConfig *KratixConfig) time.Duration {
	if kratixConfig == nil || kratixConfig.Git == nil || kratixConfig.Git.MinimumFetchInterval == nil {
		return gitutil.DefaultMinimumFetchInterval
	}

	interval := kratixConfig.Git.MinimumFetchInterval.Duration
	if interval < 0 {
		setupLog.Error(fmt.Errorf("invalid Kratix Config"),
			"git.minimumFetchInterval cannot be negative; set to default value",
			"minimumFetchInterval", interval,
			"defaultMinimumFetchInterval", gitutil.DefaultMinimumFetchInterval)
		return gitutil.DefaultMinimumFetchInterval
	}

	return interval
}

func getRegularReconciliationInterval(kratixConfig *KratixConfig) time.Duration {
	if kratixConfig == nil || kratixConfig.ReconciliationInterval == nil {
		setupLog.Info("reconciliationInterval is nil; setting to the default value",
			"defaultReconciliationInterval", controller.DefaultReconciliationInterval)
		return controller.DefaultReconciliationInterval
	}
	return kratixConfig.ReconciliationInterval.Duration
}

func getStateStoreReconciliationInterval(kratixConfig *KratixConfig) time.Duration {
	if kratixConfig == nil || kratixConfig.StateStoreReconciliationInterval == nil {
		setupLog.Info("stateStoreReconciliationInterval is nil; setting to the default value",
			"defaultStateStoreReconciliationInterval", controller.DefaultReconciliationInterval)
		return controller.DefaultReconciliationInterval
	}
	return kratixConfig.StateStoreReconciliationInterval.Duration
}

func getReconcileAfterFailure(kratixConfig *KratixConfig) bool {
	if kratixConfig == nil || kratixConfig.Workflows.ReconcileAfterFailure == nil {
		return true
	}
	return *kratixConfig.Workflows.ReconcileAfterFailure
}

func getResourcePipelineNamespace(kratixConfig *KratixConfig) string {
	if kratixConfig == nil {
		return ""
	}
	return kratixConfig.Workflows.ResourcePipelineNamespace
}

func telemetryConfigFromKratixConfig(cfg *KratixConfig) *telemetry.Config {
	if cfg == nil || cfg.Telemetry == nil {
		return nil
	}

	tc := &telemetry.Config{
		Endpoint: cfg.Telemetry.Endpoint,
		Protocol: cfg.Telemetry.Protocol,
	}

	if cfg.Telemetry.Traces != nil {
		tc.Traces = &telemetry.SignalConfig{}
		if cfg.Telemetry.Traces.Enabled != nil {
			tc.Traces.Enabled = ptr.To(*cfg.Telemetry.Traces.Enabled)
		}
	}

	if cfg.Telemetry.Metrics != nil {
		tc.Metrics = &telemetry.SignalConfig{}
		if cfg.Telemetry.Metrics.Enabled != nil {
			tc.Metrics.Enabled = ptr.To(*cfg.Telemetry.Metrics.Enabled)
		}
	}

	if cfg.Telemetry.Insecure != nil {
		tc.Insecure = ptr.To(*cfg.Telemetry.Insecure)
	}

	if len(cfg.Telemetry.Headers) > 0 {
		tc.Headers = maps.Clone(cfg.Telemetry.Headers)
	}

	return tc
}

func isStructuredLoggingEnabled(cfg *KratixConfig) bool {
	if cfg == nil || cfg.Logging == nil || cfg.Logging.Structured == nil {
		return true
	}
	return *cfg.Logging.Structured
}

func logLevelFromKratixConfig(cfg *KratixConfig) (zapcore.LevelEnabler, string, error) {
	if cfg == nil || cfg.Logging == nil || cfg.Logging.Level == nil {
		return nil, "", nil
	}

	levelValue := strings.ToLower(strings.TrimSpace(*cfg.Logging.Level))
	if levelValue == "" {
		return nil, "", nil
	}

	var minLevel zapcore.Level
	switch levelValue {
	case "trace":
		minLevel = zapcore.Level(-2)
	case "debug":
		minLevel = zapcore.DebugLevel
	case "info":
		minLevel = zapcore.InfoLevel
	case "warn", "warning":
		minLevel = zapcore.WarnLevel
		levelValue = "warn"
	case "error":
		minLevel = zapcore.ErrorLevel
	default:
		return nil, "", fmt.Errorf("unsupported logging.level %q", levelValue)
	}

	levelEnabler := uberzap.NewAtomicLevelAt(minLevel)
	return levelEnabler, levelValue, nil
}

func configureLoggerFromConfig(opts *zap.Options, cfg *KratixConfig, logger logr.Logger) bool {
	if opts == nil {
		return true
	}

	structured := isStructuredLoggingEnabled(cfg)
	opts.Development = !structured

	// Ensure the Structured flag in the config overrides any CLI encoder selections.
	opts.Encoder = nil
	opts.NewEncoder = nil

	if levelEnabler, levelName, err := logLevelFromKratixConfig(cfg); err != nil {
		logger.Error(err, "unable to configure logging level from Kratix config; using default log level")
	} else if levelEnabler != nil {
		opts.Level = levelEnabler
		logger.Info("configured log level from Kratix config", "level", levelName)
	}

	return structured
}

func setLeaderElectConfig(mgrOptions *ctrl.Options, kConfig *KratixConfig) {
	if kConfig.ControllerLeaderElection.LeaseDuration != nil {
		mgrOptions.LeaseDuration = &kConfig.ControllerLeaderElection.LeaseDuration.Duration
		setupLog.Info("controller leader election configured", "LeaseDuration", *mgrOptions.LeaseDuration)
	}
	if kConfig.ControllerLeaderElection.RenewDeadline != nil {
		mgrOptions.RenewDeadline = &kConfig.ControllerLeaderElection.RenewDeadline.Duration
		setupLog.Info("controller leader election configured", "RenewDeadline", *mgrOptions.RenewDeadline)
	}
	if kConfig.ControllerLeaderElection.RetryPeriod != nil {
		mgrOptions.RetryPeriod = &kConfig.ControllerLeaderElection.RetryPeriod.Duration
		setupLog.Info("controller leader election configured", "RetryPeriod", *mgrOptions.RetryPeriod)
	}
}

func jobCacheSelector() labels.Selector {
	requirement, err := labels.NewRequirement(
		platformv1alpha1.ManagedByLabel,
		selection.Equals,
		[]string{platformv1alpha1.ManagedByLabelValue},
	)
	if err != nil {
		panic(fmt.Sprintf("failed to build job cache label selector: %v", err))
	}
	return labels.NewSelector().Add(*requirement)
}
