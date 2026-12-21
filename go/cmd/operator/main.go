package main

import (
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1alpha1 "github.com/zdavison/boilerhouse/go/api/v1alpha1"
	"github.com/zdavison/boilerhouse/go/internal/operator"
)

func main() {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
	log := ctrl.Log.WithName("operator")

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = networkingv1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)

	namespace := os.Getenv("K8S_NAMESPACE")
	if namespace == "" {
		namespace = "boilerhouse"
	}

	metricsAddr := os.Getenv("METRICS_PORT")
	if metricsAddr == "" {
		metricsAddr = ":9464"
	} else {
		metricsAddr = ":" + metricsAddr
	}

	leaderElect := os.Getenv("LEADER_ELECT") != "false"

	// CLAIM_SHARDS splits claims across that many operator replicas (default 1);
	// CLAIM_SHARD is this replica's index, 0-based. Each shard has its own leader
	// lease, and only shard 0 runs the workload, pool and trigger controllers.
	shard, err := operator.ParseClaimShard(os.Getenv("CLAIM_SHARDS"), os.Getenv("CLAIM_SHARD"))
	if err != nil {
		log.Error(err, "invalid claim shard configuration")
		os.Exit(1)
	}

	healthAddr := os.Getenv("HEALTH_PORT")
	if healthAddr == "" {
		healthAddr = ":8081"
	} else {
		healthAddr = ":" + healthAddr
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                  scheme,
		Cache:                   cacheOptions(os.Getenv("WATCH_NAMESPACES")),
		LeaderElection:          leaderElect,
		LeaderElectionID:        shard.LeaderElectionID("boilerhouse-operator"),
		LeaderElectionNamespace: namespace,
		HealthProbeBindAddress:  healthAddr,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
	})
	if err != nil {
		log.Error(err, "unable to create manager")
		os.Exit(1)
	}

	// Register all controllers.
	workloadsDir := os.Getenv("WORKLOADS_DIR")

	if shard.Primary() {
		if err := (&operator.WorkloadReconciler{
			Client:       mgr.GetClient(),
			Scheme:       mgr.GetScheme(),
			WorkloadsDir: workloadsDir,
		}).SetupWithManager(mgr); err != nil {
			log.Error(err, "unable to create controller", "controller", "WorkloadReconciler")
			os.Exit(1)
		}
	}

	if shard.Primary() {
		if err := (&operator.PoolReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
		}).SetupWithManager(mgr); err != nil {
			log.Error(err, "unable to create controller", "controller", "PoolReconciler")
			os.Exit(1)
		}
	}

	snapshots := operator.NewSnapshotManager(namespace, mgr.GetClient(), mgr.GetConfig())
	// Caps one snapshot archive (bytes). The archive streams through the
	// operator, so this bounds the shared snapshots PVC rather than the
	// operator's memory. Unset or unreadable means the built-in default.
	snapshots.MaxArchiveBytes = operator.ParseMaxSnapshotBytes(os.Getenv("MAX_SNAPSHOT_BYTES"))
	// Bounds one exec into a pod (snapshot extract, inject, checks), so a hung
	// pod frees its worker. A Go duration; unset or unreadable means 15m.
	snapshots.ExecTimeout = operator.ParseSnapshotExecTimeout(os.Getenv("SNAPSHOT_EXEC_TIMEOUT"))

	// CLAIM_WORKERS is how many claims reconcile at once (default 8);
	// CLAIM_RECONCILE_TIMEOUT bounds one reconcile (a Go duration, default 60m).
	if err := (&operator.ClaimReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Snapshots:        snapshots,
		Namespace:        namespace,
		Workers:          operator.ParseClaimWorkers(os.Getenv("CLAIM_WORKERS")),
		ReconcileTimeout: operator.ParseClaimReconcileTimeout(os.Getenv("CLAIM_RECONCILE_TIMEOUT")),
		Shard:            shard,
	}).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to create controller", "controller", "ClaimReconciler")
		os.Exit(1)
	}

	if shard.Primary() {
		if err := (&operator.TriggerReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
		}).SetupWithManager(mgr); err != nil {
			log.Error(err, "unable to create controller", "controller", "TriggerReconciler")
			os.Exit(1)
		}
	}

	// Add health and readiness checks.
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	log.Info("starting operator")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "operator exited with error")
		os.Exit(1)
	}
}

// cacheOptions scopes the manager's informer cache to the namespaces named in
// WATCH_NAMESPACES (comma-separated). The manager's client is cache-backed, so
// the first read of a Pod, ConfigMap or Secret otherwise starts an informer
// over every such object in the cluster.
//
// An empty value keeps the cache cluster-wide, which is the historical
// behaviour and what a multi-namespace deployment needs.
func cacheOptions(watch string) cache.Options {
	opts := cache.Options{}
	namespaces := map[string]cache.Config{}
	for _, ns := range strings.Split(watch, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			namespaces[ns] = cache.Config{}
		}
	}
	if len(namespaces) > 0 {
		opts.DefaultNamespaces = namespaces
	}
	return opts
}
