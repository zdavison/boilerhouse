package api

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zdavison/boilerhouse/go/internal/claimtoken"
	"github.com/zdavison/boilerhouse/go/internal/scope"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestSecretToAuthReadsAnnotations: identity now rides annotations.
func TestSecretToAuthReadsAnnotations(t *testing.T) {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Labels: map[string]string{claimtoken.LabelAPIToken: "true"},
		Annotations: map[string]string{
			claimtoken.AnnotationTenant:   "tenant-a",
			claimtoken.AnnotationWorkload: "cb-nightly-report-bot-052a41d4",
			claimtoken.AnnotationClaim:    "claim-nightly-report-bot-052a41d4-cb-nightly-report-bot-052a41d4",
			claimtoken.AnnotationScopes:   "instance:read,instance:write",
		},
	}}
	ac, _ := secretToAuth(sec)
	assert.Equal(t, "tenant-a", ac.TenantID)
	assert.Equal(t, "cb-nightly-report-bot-052a41d4", ac.Workload)
	assert.Equal(t, "claim-nightly-report-bot-052a41d4-cb-nightly-report-bot-052a41d4", ac.ClaimID)
	assert.Equal(t, []scope.Scope{"instance:read", "instance:write"}, ac.Scopes)
}

// TestSecretToAuthFallsBackToLegacyLabels: a token minted BEFORE the move keeps
// authenticating. Its Secret outlives the rollout, and losing the tenant/workload
// would silently widen or empty the caller's scope rather than fail loudly.
func TestSecretToAuthFallsBackToLegacyLabels(t *testing.T) {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Labels: map[string]string{
			claimtoken.LabelAPIToken: "true",
			claimtoken.LabelTenant:   "tenant-legacy",
			claimtoken.LabelWorkload: "cb-old",
			claimtoken.LabelClaim:    "claim-old-cb-old",
		},
		Annotations: map[string]string{claimtoken.AnnotationScopes: "instance:read"},
	}}
	ac, _ := secretToAuth(sec)
	assert.Equal(t, "tenant-legacy", ac.TenantID)
	assert.Equal(t, "cb-old", ac.Workload)
	assert.Equal(t, "claim-old-cb-old", ac.ClaimID)
}

// TestSecretToAuthAnnotationWinsOverLabel: during the overlap a Secret may carry
// both; the annotation is the current one.
func TestSecretToAuthAnnotationWinsOverLabel(t *testing.T) {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Labels:      map[string]string{claimtoken.LabelTenant: "stale"},
		Annotations: map[string]string{claimtoken.AnnotationTenant: "current"},
	}}
	ac, _ := secretToAuth(sec)
	assert.Equal(t, "current", ac.TenantID)
}
