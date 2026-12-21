package operator

import (
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1alpha1 "github.com/zdavison/boilerhouse/go/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// hangingSnapshotter's ExtractAndStore blocks until its context ends, the way an
// exec into a hung pod does. entered is closed on the first call.
type hangingSnapshotter struct {
	entered chan struct{}
	once    sync.Once
}

func (h *hangingSnapshotter) HasSnapshot(context.Context, string, string) (bool, error) {
	return false, nil
}
func (h *hangingSnapshotter) InjectSnapshot(context.Context, string, string, string) error {
	return nil
}
func (h *hangingSnapshotter) ExtractAndStore(ctx context.Context, _, _, _ string, _ []string) error {
	h.once.Do(func() { close(h.entered) })
	<-ctx.Done()
	return ctx.Err()
}
func (h *hangingSnapshotter) DeleteSnapshot(context.Context, string, string) error { return nil }

// TestClaimController_HungReleaseDoesNotBlockOtherClaims runs the claim
// controller in a manager, as the operator does. One claim's release hangs in
// its snapshot extract; a second claim must still get its pod.
func TestClaimController_HungReleaseDoesNotBlockOtherClaims(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "config", "crd", "bases-go")},
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	defer func() { _ = env.Stop() }()

	s := k8sruntime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, v1alpha1.AddToScheme(s))
	k8sClient, err := client.New(cfg, client.Options{Scheme: s})
	require.NoError(t, err)
	ctx := context.Background()

	// A long idle timeout, so claim A cannot release itself during the warm-up
	// reconciles below. Its release is forced later by backdating its activity.
	wl := hibernateOverlayWorkload("parallel-wl", 60)
	require.NoError(t, k8sClient.Create(ctx, wl))
	wlr := &WorkloadReconciler{Client: k8sClient, Scheme: s}
	for i := 0; i < 3; i++ {
		_, err := wlr.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: wl.Name, Namespace: "default"}})
		require.NoError(t, err)
	}

	snap := &hangingSnapshotter{entered: make(chan struct{})}

	// Claim A reaches Active, then goes idle, so its next reconcile releases it
	// and hangs in the extract.
	hung := &v1alpha1.BoilerhouseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "hung-claim", Namespace: "default"},
		Spec:       v1alpha1.BoilerhouseClaimSpec{TenantId: "hung", WorkloadRef: wl.Name},
	}
	require.NoError(t, k8sClient.Create(ctx, hung))
	direct := &ClaimReconciler{Client: k8sClient, Scheme: s, Snapshots: snap}
	hungKey := types.NamespacedName{Name: hung.Name, Namespace: "default"}
	// Bounded, so a release during warm-up fails the precondition below instead
	// of blocking in the hanging snapshotter for ever.
	warmCtx, cancelWarm := context.WithTimeout(ctx, time.Minute)
	defer cancelWarm()
	for i := 0; i < 5; i++ {
		_, err := direct.Reconcile(warmCtx, reconcile.Request{NamespacedName: hungKey})
		require.NoError(t, err)
		populateEmptyPodIPs(t, ctx, k8sClient, "default")
	}
	require.NoError(t, k8sClient.Get(ctx, hungKey, hung))
	require.Equal(t, "Active", hung.Status.Phase, "precondition: claim A must be Active")
	hung.Annotations = map[string]string{annotationLastActivity: time.Now().Add(-time.Hour).Format(time.RFC3339)}
	require.NoError(t, k8sClient.Update(ctx, hung))

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 s,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: ptrTo(true)},
	})
	require.NoError(t, err)
	// Default worker count. The short deadline ends the hung release well after
	// the window below, so the test ends instead of hanging if claims are
	// handled one at a time.
	require.NoError(t, (&ClaimReconciler{
		Client: mgr.GetClient(), Scheme: s, Snapshots: snap, ReconcileTimeout: 30 * time.Second,
	}).SetupWithManager(mgr))

	mgrCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = mgr.Start(mgrCtx); close(done) }()
	defer func() { stop(); <-done }()

	select {
	case <-snap.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("claim A never started its release")
	}

	// Claim B arrives while A's release is hung.
	other := &v1alpha1.BoilerhouseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "other-claim", Namespace: "default"},
		Spec:       v1alpha1.BoilerhouseClaimSpec{TenantId: "other", WorkloadRef: wl.Name},
	}
	require.NoError(t, k8sClient.Create(ctx, other))

	assert.Eventually(t, func() bool {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace("default"),
			client.MatchingLabels{LabelTenant: "other", LabelWorkload: wl.Name}); err != nil {
			return false
		}
		return len(pods.Items) == 1
	}, 15*time.Second, 200*time.Millisecond, "claim B must get its pod while claim A's release is hung")
}

func TestClaimController_ControllerOptionsDefaults(t *testing.T) {
	opts := (&ClaimReconciler{}).controllerOptions()
	assert.Equal(t, defaultClaimWorkers, opts.MaxConcurrentReconciles)
	assert.Equal(t, defaultClaimReconcileTimeout, opts.ReconciliationTimeout)

	opts = (&ClaimReconciler{Workers: 3, ReconcileTimeout: time.Minute}).controllerOptions()
	assert.Equal(t, 3, opts.MaxConcurrentReconciles)
	assert.Equal(t, time.Minute, opts.ReconciliationTimeout)
}

func TestParseClaimLimits(t *testing.T) {
	assert.Equal(t, defaultClaimWorkers, ParseClaimWorkers(""))
	assert.Equal(t, defaultClaimWorkers, ParseClaimWorkers("0"))
	assert.Equal(t, defaultClaimWorkers, ParseClaimWorkers("lots"))
	assert.Equal(t, 16, ParseClaimWorkers(" 16 "))

	assert.Equal(t, defaultClaimReconcileTimeout, ParseClaimReconcileTimeout(""))
	assert.Equal(t, defaultClaimReconcileTimeout, ParseClaimReconcileTimeout("-1m"))
	assert.Equal(t, 45*time.Minute, ParseClaimReconcileTimeout("45m"))

	assert.Equal(t, defaultSnapshotExecTimeout, ParseSnapshotExecTimeout("soon"))
	assert.Equal(t, 10*time.Minute, ParseSnapshotExecTimeout("10m"))
}

// The reconcile deadline must leave room for every extract attempt to run to
// the exec timeout, or a slow release would be cut off before its retries.
func TestClaimLimits_ReconcileOutlastsExtractRetries(t *testing.T) {
	var worst time.Duration
	for _, d := range defaultExtractRetryBackoff {
		worst += defaultSnapshotExecTimeout + d
	}
	assert.Greater(t, defaultClaimReconcileTimeout, worst)
}

func ptrTo[T any](v T) *T { return &v }
