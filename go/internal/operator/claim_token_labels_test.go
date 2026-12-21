package operator

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	v1alpha1 "github.com/zdavison/boilerhouse/go/api/v1alpha1"
	"github.com/zdavison/boilerhouse/go/internal/claimtoken"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// claimFor builds a Claim whose names are all caller-chosen, the way a real one is.
func claimFor(tenant, workload, name string) *v1alpha1.BoilerhouseClaim {
	return &v1alpha1.BoilerhouseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "boilerhouse"},
		Spec: v1alpha1.BoilerhouseClaimSpec{
			TenantId:    tenant,
			WorkloadRef: workload,
		},
	}
}

// TestClaimTokenSecretLabelsAreAlwaysValid: no label value on a token Secret may be
// caller-derived. A label value is capped at 63 characters, so one that is means the
// Secret is REJECTED by the API server — the claim then never reconciles, no pod is
// ever created, and the instance hangs with nothing reporting why.
//
// The long case is real: a caller that names its claims "claim-<name>-cb-<name>"
// turned a 27-character name into a 64-character claim name, and no claim for
// that workload could start.
func TestClaimTokenSecretLabelsAreAlwaysValid(t *testing.T) {
	long := "claim-nightly-report-bot-052a41d4-cb-nightly-report-bot-052a41d4"
	assert.Greater(t, len(long), validation.LabelValueMaxLength,
		"the regression case must actually exceed the label limit")

	for _, c := range []*v1alpha1.BoilerhouseClaim{
		claimFor("tenant-a", "cb-box", "claim-box-cb-box"),
		claimFor("tenant-a", "cb-nightly-report-bot-052a41d4", long),
		claimFor(strings.Repeat("t", 200), strings.Repeat("w", 200), strings.Repeat("c", 200)),
	} {
		meta := claimTokenSecretMeta(c, ClaimTokenSecretName(c.Name), []string{"instance:read"}, "2026-08-18T00:00:00Z")
		for k, v := range meta.Labels {
			assert.Empty(t, validation.IsValidLabelValue(v),
				"label %s=%q (%d chars) would make the API server reject the Secret", k, v, len(v))
		}
		// The identity is still recorded — moved, not dropped.
		assert.Equal(t, c.Spec.TenantId, meta.Annotations[claimtoken.AnnotationTenant])
		assert.Equal(t, c.Spec.WorkloadRef, meta.Annotations[claimtoken.AnnotationWorkload])
		assert.Equal(t, c.Name, meta.Annotations[claimtoken.AnnotationClaim])
	}
}

// TestClaimTokenSecretHasOnlyTheSelectorLabel: the guard is structural — one label,
// a constant value. Adding a caller-derived label back would reintroduce the bug.
func TestClaimTokenSecretHasOnlyTheSelectorLabel(t *testing.T) {
	meta := claimTokenSecretMeta(claimFor("t", "w", "c"), "claim-key-c", []string{"instance:read"}, "")
	assert.Equal(t, map[string]string{claimtoken.LabelAPIToken: "true"}, meta.Labels)
}
