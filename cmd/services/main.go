// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	miloprovider "go.miloapis.com/milo/pkg/multicluster-runtime/milo"
	milowebhook "go.miloapis.com/milo/pkg/webhook"
	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
	"go.miloapis.com/service-catalog/internal/clientmetrics"
	"go.miloapis.com/service-catalog/internal/config"
	"go.miloapis.com/service-catalog/internal/controller"
	serviceswebhooks "go.miloapis.com/service-catalog/internal/webhook/v1alpha1"
	consumer "go.miloapis.com/service-catalog/pkg/multicluster-runtime/consumer"
	"go.miloapis.com/service-catalog/pkg/multicluster-runtime/e2esingle"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
	codecs   = serializer.NewCodecFactory(scheme, serializer.EnableStrict)

	// Build metadata, set via -ldflags at build time. See Dockerfile.
	version      = "dev"
	gitCommit    = "unknown"
	gitTreeState = "unknown"
	buildDate    = "unknown"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(config.AddToScheme(scheme))
	utilruntime.Must(config.RegisterDefaults(scheme))
	utilruntime.Must(servicesv1alpha1.AddToScheme(scheme))
	utilruntime.Must(billingv1alpha1.AddToScheme(scheme))
	utilruntime.Must(quotav1alpha1.AddToScheme(scheme))
	utilruntime.Must(resourcemanagerv1alpha1.AddToScheme(scheme))

	// +kubebuilder:scaffold:scheme
}

// reviewSlackWebhookEnv names the Slack incoming webhook that requests waiting
// for a provider's approval are posted to. It is read from the environment
// because the URL is a credential.
const reviewSlackWebhookEnv = "SERVICES_REVIEW_SLACK_WEBHOOK_URL"

func main() {
	var enableLeaderElection bool
	var leaderElectionNamespace string
	var leaseDuration time.Duration
	var renewDeadline time.Duration
	var retryPeriod time.Duration
	var cacheSyncTimeout time.Duration
	var probeAddr string
	var serverConfigFile string
	var enableSingleClusterForE2ETests bool
	var kubeAPIQPS float64
	var kubeAPIBurst int
	var staffPortalURL string

	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&leaderElectionNamespace, "leader-elect-namespace", "", "The namespace to use for leader election.")
	flag.DurationVar(&leaseDuration, "leader-elect-lease-duration", 15*time.Second,
		"How long non-leader replicas wait before taking over an unrenewed lease.")
	flag.DurationVar(&renewDeadline, "leader-elect-renew-deadline", 10*time.Second,
		"How long the leader keeps retrying a lease renewal before giving up leadership. Must be less than the lease duration.")
	flag.DurationVar(&retryPeriod, "leader-elect-retry-period", 2*time.Second,
		"How long replicas wait between attempts to acquire or renew the lease.")
	flag.DurationVar(&cacheSyncTimeout, "cache-sync-timeout", 2*time.Minute,
		"How long each controller waits for its caches to sync at startup before the manager exits.")
	flag.StringVar(&serverConfigFile, "server-config", "", "path to the server config file")
	flag.Float64Var(&kubeAPIQPS, "kube-api-qps", float64(defaultKubeAPIQPS),
		"Requests per second each Milo client may sustain. Clients are per kind per project, so this limits "+
			"one kind in one project, not the whole operator. A negative value turns client-side throttling off; 0 is rejected.")
	flag.IntVar(&kubeAPIBurst, "kube-api-burst", defaultKubeAPIBurst,
		"Requests each Milo client may send at once before --kube-api-qps applies. Must be positive unless --kube-api-qps is negative.")
	flag.IntVar(&projectEngagementWorkers, "project-engagement-workers", defaultProjectEngagementWorkers,
		"Project control planes each Milo provider connects to at once. Each one lists every kind the operator "+
			"watches in that project, so this bounds the startup load on Milo. Must be positive.")
	flag.StringVar(&staffPortalURL, "staff-portal-url", "https://staff.datum.net",
		"Base URL of the staff portal, for links in Slack messages about requests waiting for review.")
	flag.BoolVar(&enableSingleClusterForE2ETests, "enable-single-cluster-for-e2e-tests", false,
		"DANGEROUS outside e2e: replaces the Milo multicluster provider with one that resolves every "+
			"project name (consumer and provider alike) to this single cluster, so ServiceEntitlement/"+
			"ServiceConsumer/ProjectSuspensionPropagation can be exercised without a real Milo control "+
			"plane. Collapses project isolation entirely — must never be set outside the e2e chainsaw suite.")

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// Before any client exists, so every request is measured.
	clientmetrics.Register()

	controllerOpts := ctrlconfig.Controller{CacheSyncTimeout: cacheSyncTimeout}

	setupLog.Info("starting services",
		"version", version,
		"gitCommit", gitCommit,
		"gitTreeState", gitTreeState,
		"buildDate", buildDate,
	)

	var serverConfig config.ServicesOperator
	var configData []byte
	if len(serverConfigFile) > 0 {
		var err error
		configData, err = os.ReadFile(serverConfigFile)
		if err != nil {
			setupLog.Error(fmt.Errorf("unable to read server config from %q", serverConfigFile), "")
			os.Exit(1)
		}
	}

	if err := runtime.DecodeInto(codecs.UniversalDecoder(), configData, &serverConfig); err != nil {
		setupLog.Error(err, "unable to decode server config")
		os.Exit(1)
	}

	setupLog.Info("server config", "config", serverConfig)

	// Register Location before constructing the manager so reads use the shared
	// informer cache instead of issuing a live GET for every pair.
	scheme.AddKnownTypeWithName(controller.LocationGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(controller.LocationGVK.GroupVersion().WithKind(controller.LocationGVK.Kind+"List"), &unstructured.UnstructuredList{})

	// Services resources live in the Milo control plane, not in the cluster
	// that hosts the controller pod. Connect directly to Milo using the
	// configured kubeconfig, falling back to ctrl.GetConfig() for local /
	// in-cluster development where they happen to be the same cluster.
	if err := validateClientRateLimits(float32(kubeAPIQPS), kubeAPIBurst); err != nil {
		setupLog.Error(err, "invalid client rate limits")
		os.Exit(1)
	}
	if projectEngagementWorkers < 1 {
		setupLog.Error(fmt.Errorf("--project-engagement-workers must be positive, got %d", projectEngagementWorkers), "invalid project engagement workers")
		os.Exit(1)
	}
	cfg, err := miloRestConfig(&serverConfig, float32(kubeAPIQPS), kubeAPIBurst)
	if err != nil {
		setupLog.Error(err, "unable to load rest config")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()

	// Build a direct (non-cached) client so the metrics and webhook TLS
	// option builders have a Secret-capable client available before the
	// manager (and its cache) have started. The client is invoked lazily
	// from within TLS GetCertificate callbacks, so reads happen after the
	// manager is running.
	bootstrapClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to create bootstrap client")
		os.Exit(1)
	}

	metricsServerOptions := serverConfig.MetricsServer.Options(ctx, bootstrapClient)

	var webhookServer webhook.Server
	if serverConfig.WebhookServer != nil {
		// Wrap with the cluster-aware server so admission handlers can resolve
		// which project control plane a request targets (via the
		// iam.miloapis.com/parent-name extra) and authorize the caller there.
		webhookServer = milowebhook.NewClusterAwareServer(webhook.NewServer(
			serverConfig.WebhookServer.Options(ctx, bootstrapClient),
		))
	} else {
		setupLog.Info("webhookServer not configured; admission webhook server disabled")
	}

	// Every elected manager in this process shares these leader-election
	// fields; each keeps its own lease ID.
	election := electionOptions(cfg, enableLeaderElection, leaderElectionNamespace, &leaseDuration, &renewDeadline, &retryPeriod)

	mgr, err := ctrl.NewManager(cfg, withElection(ctrl.Options{
		Scheme:                 scheme,
		Controller:             controllerOpts,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElectionID:       "services.miloapis.com",
	}, election))
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = (&controller.ServiceReconciler{}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Service")
		os.Exit(1)
	}
	if err = (&controller.ServiceConfigurationReconciler{}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ServiceConfiguration")
		os.Exit(1)
	}
	// The platform owner's allowlist of agents that reach every project
	// without an entitlement (#93). It lives here, in the operator's own
	// config, because providers cannot write it: an agent asking for
	// spec.visibility.entitlement None is honoured only if it is listed.
	// Read once; changing it takes a restart.
	if err := serverConfig.Capabilities.Validate(); err != nil {
		setupLog.Error(err, "invalid capabilities config")
		os.Exit(1)
	}
	entitlementFreeAgents := serverConfig.Capabilities.EntitlementFreeAgentSet()
	setupLog.Info("agents allowed to reach every project", "entitlementFreeAgents", serverConfig.Capabilities.EntitlementFreeAgents)
	if err = (&controller.ServiceAgentReconciler{EntitlementFreeAgents: entitlementFreeAgents}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ServiceAgent")
		os.Exit(1)
	}

	if err = (&controller.ServiceAvailabilityReconciler{}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ServiceAvailability")
		os.Exit(1)
	}
	if err = (&controller.OrganizationDefaultsReconciler{Scheme: scheme}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "OrganizationDefaults")
		os.Exit(1)
	}
	if err = (&controller.BillingEntitlementDefaultsReconciler{Scheme: scheme}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "BillingEntitlementDefaults")
		os.Exit(1)
	}

	// ServiceEntitlement and ServiceConsumer live in project virtual control
	// planes. Admission needs a multicluster manager backed by the Milo
	// provider to resolve the project a request targets on every replica.
	// The provider runs on its own manager rather than on mgr, so that
	// project discovery and cluster engagement are not leader-gated; see
	// newDiscoveryManager. It doubles as the multicluster manager's local
	// manager.
	discoveryMgr, err := newDiscoveryManager(cfg, controllerOpts)
	if err != nil {
		setupLog.Error(err, "unable to create project discovery manager")
		os.Exit(1)
	}

	var provider mcProvider
	if enableSingleClusterForE2ETests {
		setupLog.Info("enable-single-cluster-for-e2e-tests is set: using e2esingle provider, " +
			"NOT the Milo multicluster provider — project isolation is disabled")
		provider = e2esingle.New(mgr)
	} else {
		miloProvider, err := newMiloProvider(discoveryMgr, miloprovider.Options{
			InternalServiceDiscovery: false,
			ProjectRestConfig:        cfg,
			// Engaged project clusters must use our scheme; without it their cache
			// falls back to the client-go global scheme, which lacks the
			// services.miloapis.com types, and every ServiceEntitlement /
			// ServiceConsumer / Location watch fails with "kind must be
			// registered to the Scheme".
			ClusterOptions: []cluster.Option{
				func(o *cluster.Options) { o.Scheme = scheme },
			},
		})
		if err != nil {
			setupLog.Error(err, "unable to create Milo multicluster provider")
			os.Exit(1)
		}
		provider = miloProvider
	}

	mcMgr, err := newMulticlusterManager(discoveryMgr, provider)
	if err != nil {
		setupLog.Error(err, "unable to create multicluster manager")
		os.Exit(1)
	}

	// mcMgr engages every project on every replica so admission can resolve
	// them, which also means anything registered on it runs on every replica.
	// The controllers that write to project planes run on electedMcMgr
	// instead, which only the lease holder starts; see
	// newElectedMulticlusterManager. Under e2esingle the deployment is a
	// single replica and the provider resolves every project to one cluster,
	// so mcMgr serves both roles.
	electedMcMgr := mcMgr
	if !enableSingleClusterForE2ETests {
		electedMcMgr, err = newElectedMulticlusterManager(cfg, controllerOpts, election)
		if err != nil {
			setupLog.Error(err, "unable to create elected project controller manager")
			os.Exit(1)
		}
	}

	reviewNotifier := &controller.ReviewNotifier{
		SlackWebhookURL: os.Getenv(reviewSlackWebhookEnv),
		StaffPortalURL:  staffPortalURL,
	}
	if reviewNotifier.SlackWebhookURL == "" {
		setupLog.Info(reviewSlackWebhookEnv + " not set; requests waiting for review won't be posted to Slack")
	}
	if err = (&controller.ServiceEntitlementReconciler{Scheme: scheme, ReviewNotifier: reviewNotifier}).SetupWithManager(electedMcMgr, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ServiceEntitlement")
		os.Exit(1)
	}
	if err = (&controller.ServiceActivationRequestReconciler{Scheme: scheme}).SetupWithManager(electedMcMgr, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ServiceActivationRequest")
		os.Exit(1)
	}
	if err = (&controller.ServiceConsumerReconciler{Scheme: scheme}).SetupWithManager(electedMcMgr, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ServiceConsumer")
		os.Exit(1)
	}
	if err = (&controller.ProjectSuspensionPropagationReconciler{Scheme: scheme}).SetupWithManager(mgr, mcMgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ProjectSuspensionPropagation")
		os.Exit(1)
	}
	// Provisioning runs on the all-projects manager because each reconcile
	// reaches two project planes: the consumer's and the provider's source
	// project. The consumer-scoped manager below is narrower.
	if err = (&controller.ProvisioningReconciler{Scheme: scheme}).SetupWithManager(electedMcMgr, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Provisioning")
		os.Exit(1)
	}
	// Location projection runs either on the elected all-projects manager
	// (today's default) or, when consumer-scoped projection is enabled, on a
	// dedicated multicluster manager whose membership is driven by the consumer
	// provider — only consumer projects with an active ServiceConsumer for one
	// of the configured services. The reconciler is unchanged in either case;
	// only which manager hosts it differs. Its rootClient stays pinned to the
	// all-projects manager's client, where the cluster-scoped
	// ServiceConfiguration / ServiceAvailability / Location objects live.
	// Everything that runs beside the primary manager, started and stopped
	// with it by runUntilManagerStops.
	var workers []func(context.Context) error

	if csp := serverConfig.ConsumerScopedProjection; csp != nil {
		if csp.ProviderProject == "" {
			setupLog.Error(fmt.Errorf("consumerScopedProjection.providerProject must be set"),
				"invalid consumer-scoped projection config")
			os.Exit(1)
		}

		// The provider project hosts this operator's ServiceConsumer objects.
		// Build a manager pointed at its control plane; the consumer provider
		// reads the provider project from this manager's rest.Config and
		// re-addresses it per consumer project when engaging.
		providerProjectCfg, err := consumer.ProjectRestConfig(cfg, csp.ProviderProject)
		if err != nil {
			setupLog.Error(err, "unable to build provider-project rest config")
			os.Exit(1)
		}

		// No leader election of its own: it derives leadership from
		// consumerMcMgr instead, and is only started once that manager is
		// elected. See the Start goroutine below for why a second lease here
		// would be actively harmful.
		providerMgr, err := ctrl.NewManager(providerProjectCfg, ctrl.Options{
			Scheme:     scheme,
			Controller: controllerOpts,
			Metrics: metricsserver.Options{
				// Avoid port conflict with the primary manager's metrics server.
				BindAddress: "0",
			},
		})
		if err != nil {
			setupLog.Error(err, "unable to create provider-project manager")
			os.Exit(1)
		}

		consumerOpts := consumer.Options{
			// mgr.GetClient() is pointed at the base Milo URL where cluster-scoped
			// Service objects live; providerMgr is project-scoped and cannot serve them.
			RootClient: mgr.GetClient(),
			// Canonical Service.spec.serviceName values the catalog owns.
			ServiceNames: csp.ServiceNames,
			// Engaged consumer clusters must use our scheme; without it their
			// cache falls back to the client-go global scheme and every
			// consumer-side projection / ServiceEntitlement watch fails
			// with "kind must be registered to the Scheme".
			ClusterOptions: []cluster.Option{
				func(o *cluster.Options) { o.Scheme = scheme },
			},
			// Service-specific resources use the provider's label-scoped cleanup.
			// Shared Locations and availability mirrors use ProjectionTeardown.
			ManagedResources: []schema.GroupVersionKind{
				// What the project's AI assistant is allowed to do. Left behind
				// on deactivation it would keep offering a service the customer
				// no longer pays for.
				{Group: "capabilities.assistant.miloapis.com", Version: "v1alpha1", Kind: "CapabilityBinding"},
			},
			Teardowns: []consumer.Teardown{controller.ProjectionTeardown{}},
		}
		consumerProvider, err := consumer.New(providerMgr, consumerOpts)
		if err != nil {
			setupLog.Error(err, "unable to create consumer provider")
			os.Exit(1)
		}

		// mcmanager.Options is controller-runtime's manager.Options verbatim and
		// mcmanager.New passes it straight to manager.New, so this manager
		// uses the same leader-election setting as the primary one — including routing the
		// Location projection controller and the auto-wired consumerProvider.Start
		// into the leader-election runnable group.
		//
		// When leader election is enabled, this is the one lease that decides which replica projects into
		// consumer projects. Unlike the all-projects manager (see
		// newDiscoveryManager and #62), nothing here has to work on a
		// non-leader: consumerMcMgr hosts only the projection reconcilers,
		// and no webhook resolves clusters through it. Its ID is distinct from
		// the primary manager's so the two do not contend for one lease — they
		// are separate managers in the same process and would otherwise elect
		// each other out.
		consumerMcMgr, err := mcmanager.New(cfg, consumerProvider, withElection(mcmanager.Options{
			Scheme:     scheme,
			Controller: controllerOpts,
			Metrics: metricsserver.Options{
				BindAddress: "0",
			},
			LeaderElectionID: "consumer-projection.services.miloapis.com",
		}, election))
		if err != nil {
			setupLog.Error(err, "unable to create consumer multicluster manager")
			os.Exit(1)
		}

		if err = (&controller.LocationProjectionReconciler{Scheme: scheme}).SetupWithManager(consumerMcMgr, mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "LocationProjection")
			os.Exit(1)
		}
		// Here the controller only sees consumer projects of this operator's
		// own services, so an allowlisted agent asking for
		// spec.visibility.entitlement None reaches those projects, not every
		// project on the platform (#93).
		if err = (&controller.CapabilityBindingReconciler{
			Scheme:                scheme,
			EntitlementFreeAgents: entitlementFreeAgents,
		}).SetupWithManager(consumerMcMgr, mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "CapabilityBinding")
			os.Exit(1)
		}

		// The provider watch (gated on provider-project readiness) and the consumer
		// multicluster manager each block, so each runs as its own worker —
		// mirroring the mcMgr wiring below. consumerProvider implements
		// multicluster.ProviderRunnable, so consumerMcMgr.Start calls
		// consumerProvider.Start automatically; no separate goroutine needed.
		// The consumer manager engages no local "" cluster: its membership is
		// exclusively the consumer projects the provider hands it.
		workers = append(workers, func(ctx context.Context) error {
			if err := consumer.WaitProviderProjectReady(ctx, cfg, csp.ProviderProject); err != nil {
				return fmt.Errorf("provider project did not become ready: %w", err)
			}

			// Hold the provider-project manager until this replica leads the
			// consumer projection, so the whole consumer-scoped path is
			// single-active off ONE lease. A second, independent lease here
			// would be worse than none: the two elections are decided
			// separately, so a replica could hold this one while another holds
			// consumerMcMgr's — and then neither engages anything. The
			// ServiceConsumer reconciler that drives engagement lives on this
			// manager, while the multicluster.Aware it engages through is only
			// bound by consumerProvider.Start on consumerMcMgr. Split those
			// across pods and the reconciler requeues forever on an unbound
			// manager in one and never runs in the other.
			//
			// Elected() is closed immediately when leader election is off, so
			// this is a no-op for single-replica and local runs.
			select {
			case <-ctx.Done():
				return nil
			case <-consumerMcMgr.Elected():
			}

			if err := providerMgr.Start(ctx); err != nil {
				return fmt.Errorf("provider-project manager failed: %w", err)
			}
			return nil
		}, func(ctx context.Context) error {
			if err := consumerMcMgr.Start(ctx); err != nil {
				return fmt.Errorf("consumer multicluster manager failed: %w", err)
			}
			return nil
		})

		setupLog.Info("consumer-scoped projection enabled",
			"providerProject", csp.ProviderProject, "serviceNames", csp.ServiceNames)
	} else {
		if err = (&controller.LocationProjectionReconciler{Scheme: scheme}).SetupWithManager(electedMcMgr, mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "LocationProjection")
			os.Exit(1)
		}
		if err = (&controller.CapabilityBindingReconciler{
			Scheme:                scheme,
			EntitlementFreeAgents: entitlementFreeAgents,
		}).SetupWithManager(electedMcMgr, mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "CapabilityBinding")
			os.Exit(1)
		}
	}

	if serverConfig.WebhookServer != nil {
		if err = serviceswebhooks.SetupServiceWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "Service")
			os.Exit(1)
		}
		if err = serviceswebhooks.SetupServiceConfigurationWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "ServiceConfiguration")
			os.Exit(1)
		}
		if err = serviceswebhooks.SetupServiceEntitlementWebhookWithManager(mgr, mcMgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "ServiceEntitlement")
			os.Exit(1)
		}
		if enableSingleClusterForE2ETests {
			// The ServiceConsumer webhook authorizes callers via a
			// SubjectAccessReview against "which project this request
			// targets", resolved from context milowebhook.ClusterAwareServer
			// injects from the admission request's UserInfo.Extra — stamped
			// in production by Milo's per-project aggregated-apiserver proxy.
			// e2esingle has no such proxy in front of it, so that context
			// never resolves and every write would be denied. Skip
			// registering it here rather than weaken its authorization
			// model; e2e exercises the reconciler/propagation path, not
			// this webhook's authorization logic.
			setupLog.Info("enable-single-cluster-for-e2e-tests is set: skipping project-aware authorization webhook registration")
		} else if err = serviceswebhooks.SetupServiceConsumerWebhookWithManager(mgr, mcMgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "ServiceConsumer")
			os.Exit(1)
		} else if err = serviceswebhooks.SetupServiceActivationRequestWebhookWithManager(mgr, mcMgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "ServiceActivationRequest")
			os.Exit(1)
		}
		if err = serviceswebhooks.SetupServiceAvailabilityWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "ServiceAvailability")
			os.Exit(1)
		}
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

	// Engage the local manager so the root cluster is reachable as cluster "".
	// The multicluster manager runs in the background — it and the primary
	// manager each block, and the provider's engagement loop runs as one of
	// its always-running runnables.
	//
	// Skipped under e2esingle: it engages the SAME underlying mgr under its
	// own fixed name already. The multicluster coordinator tracks engagement
	// by name, not cluster identity, so engaging that same cluster under ""
	// too would start a second, duplicate informer for every mcbuilder-based
	// watch (ServiceEntitlement, Location) — each create/update then
	// fires twice, once per name, and the ""-tagged copy is rejected by
	// reconcilers that require a non-empty cluster name.
	if !enableSingleClusterForE2ETests {
		workers = append(workers, func(ctx context.Context) error {
			if err := mcMgr.Engage(ctx, "", mcMgr.GetLocalManager()); err != nil {
				return fmt.Errorf("unable to engage local cluster on multicluster manager: %w", err)
			}
			return nil
		})
	}
	workers = append(workers, func(ctx context.Context) error {
		if err := mcMgr.Start(ctx); err != nil {
			return fmt.Errorf("multicluster manager failed: %w", err)
		}
		return nil
	})
	if !enableSingleClusterForE2ETests {
		workers = append(workers, func(ctx context.Context) error {
			// controller-runtime returns from Start when this manager loses
			// its lease. The error stops every manager and the process exits,
			// so the pod restarts as one unit, including admission, instead of
			// leaving a replica that still serves webhooks but has silently
			// stopped reconciling.
			// The deployment Role grants resource-wide CRUD on coordination
			// Leases, so this lease is covered alongside the primary manager's.
			if err := electedMcMgr.Start(ctx); err != nil {
				return fmt.Errorf("elected project controller manager failed: %w", err)
			}
			return nil
		})
	}

	setupLog.Info("starting manager")
	if err := runUntilManagerStops(ctx, mgr.Start, workers...); err != nil {
		setupLog.Error(err, "manager stopped")
		os.Exit(1)
	}
}
