package operator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1alpha1 "github.com/zdavison/boilerhouse/go/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// The proxy ConfigMap's name carries the instance id, so a new one is written
// every time a pod is built. Without an owner reference nothing ever collects
// them and the set grows for the life of the cluster.
func TestClaimController_ProxyConfigMapIsOwnedByTheClaim(t *testing.T) {
	ctx, k8sClient, cleanup := setupEnvtest(t)
	defer cleanup()

	wlReconciler := &WorkloadReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}

	wl := &v1alpha1.BoilerhouseWorkload{
		ObjectMeta: metav1.ObjectMeta{Name: "cm-owner-wl", Namespace: "default"},
		Spec: v1alpha1.BoilerhouseWorkloadSpec{
			Version:   "1.0.0",
			Image:     v1alpha1.WorkloadImage{Ref: "nginx:latest"},
			Resources: v1alpha1.WorkloadResources{VCPUs: 1, MemoryMb: 256, DiskGb: 5},
			// An allowlist alone is enough to get the egress sidecar, and with
			// it the proxy ConfigMap.
			Network: &v1alpha1.WorkloadNetwork{Allowlist: []string{"example.com"}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, wl))
	wlKey := types.NamespacedName{Name: "cm-owner-wl", Namespace: "default"}
	for i := 0; i < 3; i++ {
		_, err := wlReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: wlKey})
		require.NoError(t, err)
	}

	claim := &v1alpha1.BoilerhouseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "cm-owner-claim", Namespace: "default"},
		Spec:       v1alpha1.BoilerhouseClaimSpec{TenantId: "alice", WorkloadRef: "cm-owner-wl"},
	}
	require.NoError(t, k8sClient.Create(ctx, claim))

	claimKey := types.NamespacedName{Name: "cm-owner-claim", Namespace: "default"}
	for i := 0; i < 5; i++ {
		_, err := claimReconcilerFor(k8sClient).Reconcile(ctx, reconcile.Request{NamespacedName: claimKey})
		require.NoError(t, err)
		populateEmptyPodIPs(t, ctx, k8sClient, "default")
	}

	var cms corev1.ConfigMapList
	require.NoError(t, k8sClient.List(ctx, &cms, client.InNamespace("default")))

	var proxy *corev1.ConfigMap
	for i := range cms.Items {
		if len(cms.Items[i].Name) >= 6 && cms.Items[i].Name[:6] == "proxy-" {
			proxy = &cms.Items[i]
			break
		}
	}
	require.NotNil(t, proxy, "the reconcile should have created a proxy ConfigMap")

	require.Len(t, proxy.OwnerReferences, 1, "proxy ConfigMap must be owned so it is collected")
	owner := proxy.OwnerReferences[0]
	assert.Equal(t, "BoilerhouseClaim", owner.Kind)
	assert.Equal(t, "cm-owner-claim", owner.Name)

	var stored v1alpha1.BoilerhouseClaim
	require.NoError(t, k8sClient.Get(ctx, claimKey, &stored))
	assert.Equal(t, stored.UID, owner.UID, "owner reference must point at this claim")
}

func claimReconcilerFor(c client.Client) *ClaimReconciler {
	return &ClaimReconciler{Client: c, Scheme: c.Scheme(), Namespace: "default"}
}
