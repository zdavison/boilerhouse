package operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1alpha1 "github.com/zdavison/boilerhouse/go/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestCappedWriterPassesThroughAndCounts(t *testing.T) {
	var sink bytes.Buffer
	c := &cappedWriter{w: &sink, max: 1 << 20}

	for i := 0; i < 4; i++ {
		n, err := c.Write([]byte("0123456789"))
		require.NoError(t, err)
		assert.Equal(t, 10, n)
	}
	assert.Equal(t, int64(40), c.n)
	assert.False(t, c.exceeded)
	assert.Equal(t, strings.Repeat("0123456789", 4), sink.String())
}

// Over the cap it refuses the write, passes nothing on, and records the breach.
func TestCappedWriterRefusesAndRecordsTheBreach(t *testing.T) {
	var sink bytes.Buffer
	c := &cappedWriter{w: &sink, max: 16}

	_, err := c.Write([]byte("0123456789"))
	require.NoError(t, err)

	n, err := c.Write([]byte("0123456789"))
	require.Error(t, err)
	assert.Zero(t, n, "a refused write must report writing nothing")
	assert.True(t, errors.Is(err, ErrSnapshotTooLarge), "got %v", err)
	assert.True(t, c.exceeded)
	assert.Equal(t, "0123456789", sink.String(), "nothing past the cap may reach the sink")
}

func TestCappedWriterZeroMaxIsUnlimited(t *testing.T) {
	var sink bytes.Buffer
	c := &cappedWriter{w: &sink, max: 0}
	_, err := c.Write(bytes.Repeat([]byte("x"), 1<<20))
	require.NoError(t, err)
	assert.False(t, c.exceeded)
}

// A malformed value must not mean "no cap".
func TestParseMaxSnapshotBytesFallsBackRatherThanDisablingTheCap(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int64
	}{
		{"", defaultMaxSnapshotBytes},
		{"garbage", defaultMaxSnapshotBytes},
		{"0", defaultMaxSnapshotBytes},
		{"-1", defaultMaxSnapshotBytes},
		{"1073741824", 1 << 30},
		{"  2048  ", 2048},
	} {
		assert.Equal(t, tc.want, ParseMaxSnapshotBytes(tc.in), "input %q", tc.in)
	}
}

func TestMaxArchiveBytesDefaultsWhenUnset(t *testing.T) {
	assert.Equal(t, defaultMaxSnapshotBytes, (&SnapshotManager{}).maxArchiveBytes())
	assert.Equal(t, int64(123), (&SnapshotManager{MaxArchiveBytes: 123}).maxArchiveBytes())
}

// oversizeSnapshotter always reports the archive as over the cap — the one
// extract failure that retrying cannot fix.
type oversizeSnapshotter struct{ attempts int }

func (o *oversizeSnapshotter) HasSnapshot(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}
func (o *oversizeSnapshotter) InjectSnapshot(_ context.Context, _, _, _ string) error { return nil }
func (o *oversizeSnapshotter) ExtractAndStore(_ context.Context, _, _, _ string, _ []string) error {
	o.attempts++
	return fmt.Errorf("%w: /snapshots/x.tar.gz is over 8 bytes", ErrSnapshotTooLarge)
}
func (o *oversizeSnapshotter) DeleteSnapshot(_ context.Context, _, _ string) error { return nil }

// An archive over the cap lets the deletion proceed (pod deleted, finalizer
// removed), while any other extract failure holds the finalizer for a retry.
// The second case keeps the test from passing if every failure stopped holding.
func TestOversizedSnapshotProceedsWhereOtherFailuresHold(t *testing.T) {
	for _, tc := range []struct {
		name          string
		snap          Snapshotter
		wantPods      int
		wantFinalizer bool
	}{
		{"over the cap: proceed", &oversizeSnapshotter{}, 0, false},
		{"any other failure: hold", &failingSnapshotter{}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, k8sClient, cleanup := setupEnvtest(t)
			defer cleanup()

			wlReconciler := &WorkloadReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			wl := hibernateOverlayWorkload("cap-wl", 60)
			require.NoError(t, k8sClient.Create(ctx, wl))
			wlKey := types.NamespacedName{Name: wl.Name, Namespace: "default"}
			for i := 0; i < 3; i++ {
				_, err := wlReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: wlKey})
				require.NoError(t, err)
			}

			claim := &v1alpha1.BoilerhouseClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "cap-claim", Namespace: "default"},
				Spec:       v1alpha1.BoilerhouseClaimSpec{TenantId: "dora", WorkloadRef: wl.Name},
			}
			require.NoError(t, k8sClient.Create(ctx, claim))

			cr := &ClaimReconciler{
				Client:              k8sClient,
				Scheme:              k8sClient.Scheme(),
				Snapshots:           tc.snap,
				ExtractRetryBackoff: []time.Duration{0, 0, 0},
			}
			claimKey := types.NamespacedName{Name: claim.Name, Namespace: "default"}
			for i := 0; i < 5; i++ {
				_, err := cr.Reconcile(ctx, reconcile.Request{NamespacedName: claimKey})
				require.NoError(t, err)
				populateEmptyPodIPs(t, ctx, k8sClient, "default")
			}
			var active v1alpha1.BoilerhouseClaim
			require.NoError(t, k8sClient.Get(ctx, claimKey, &active))
			require.Equal(t, "Active", active.Status.Phase, "precondition: claim must reach Active")

			require.NoError(t, k8sClient.Delete(ctx, &active))
			_, err := cr.Reconcile(ctx, reconcile.Request{NamespacedName: claimKey})
			require.NoError(t, err)

			var podList corev1.PodList
			require.NoError(t, k8sClient.List(ctx, &podList,
				client.InNamespace("default"),
				client.MatchingLabels{LabelTenant: "dora", LabelWorkload: wl.Name}))
			assert.Len(t, podList.Items, tc.wantPods,
				"pod count after a deletion whose extract failed")

			var after v1alpha1.BoilerhouseClaim
			getErr := k8sClient.Get(ctx, claimKey, &after)
			if tc.wantFinalizer {
				require.NoError(t, getErr, "claim should still exist while the finalizer is held")
				assert.Contains(t, after.Finalizers, finalizerName)
			} else if getErr == nil {
				assert.NotContains(t, after.Finalizers, finalizerName,
					"an over-cap archive must not hold the finalizer")
			}
		})
	}
}

// The same rule on the release path, which an idle hibernate takes: an archive
// over the cap releases the claim without a snapshot instead of failing the
// release and keeping the pod.
func TestOversizedSnapshotReleasesAnywayInsteadOfFailingTheRelease(t *testing.T) {
	ctx, k8sClient, cleanup := setupEnvtest(t)
	defer cleanup()

	wlReconciler := &WorkloadReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	// A long idle timeout, so the claim cannot release itself during the warm-up
	// reconciles. The release is forced below by backdating the activity.
	wl := hibernateOverlayWorkload("cap-rel-wl", 60)
	require.NoError(t, k8sClient.Create(ctx, wl))
	wlKey := types.NamespacedName{Name: wl.Name, Namespace: "default"}
	for i := 0; i < 3; i++ {
		_, err := wlReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: wlKey})
		require.NoError(t, err)
	}

	snap := &oversizeSnapshotter{}
	claim := &v1alpha1.BoilerhouseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "cap-rel-claim", Namespace: "default"},
		Spec:       v1alpha1.BoilerhouseClaimSpec{TenantId: "erin", WorkloadRef: wl.Name},
	}
	require.NoError(t, k8sClient.Create(ctx, claim))

	cr := &ClaimReconciler{
		Client:              k8sClient,
		Scheme:              k8sClient.Scheme(),
		Snapshots:           snap,
		ExtractRetryBackoff: []time.Duration{0, 0, 0},
	}
	claimKey := types.NamespacedName{Name: claim.Name, Namespace: "default"}
	for i := 0; i < 5; i++ {
		_, err := cr.Reconcile(ctx, reconcile.Request{NamespacedName: claimKey})
		require.NoError(t, err)
		populateEmptyPodIPs(t, ctx, k8sClient, "default")
	}
	var active v1alpha1.BoilerhouseClaim
	require.NoError(t, k8sClient.Get(ctx, claimKey, &active))
	require.Equal(t, "Active", active.Status.Phase, "precondition: claim must reach Active")

	// Force idle so handleActive calls releaseClaim.
	if active.Annotations == nil {
		active.Annotations = map[string]string{}
	}
	active.Annotations[annotationLastActivity] = time.Now().Add(-1 * time.Hour).Format(time.RFC3339)
	require.NoError(t, k8sClient.Update(ctx, &active))

	_, err := cr.Reconcile(ctx, reconcile.Request{NamespacedName: claimKey})
	require.NoError(t, err)

	var after v1alpha1.BoilerhouseClaim
	require.NoError(t, k8sClient.Get(ctx, claimKey, &after))
	assert.NotEqual(t, "ReleaseFailed", after.Status.Phase,
		"an over-cap archive must not fail the release")

	var podList corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podList,
		client.InNamespace("default"),
		client.MatchingLabels{LabelTenant: "erin", LabelWorkload: wl.Name}))
	assert.Empty(t, podList.Items, "the release must proceed, so the pod goes")
}
