// Package claimtoken defines the on-the-wire shape of the K8s Secret that
// holds a scoped Boilerhouse API token. It is intentionally tiny and
// dependency-free so both the operator (which writes these Secrets) and the
// API server (which reads them) can agree on one source of truth.
package claimtoken

// LabelAPIToken is the ONLY label on a token Secret. It is the selector the API
// server's cache lists by, and its value is the constant "true".
//
// The identity a token carries — tenant, workload, claim — rides ANNOTATIONS
// instead (see below). A label VALUE is capped at 63 characters by Kubernetes,
// and all three are names a caller chooses, so any one of them can exceed it;
// nothing selects token Secrets by those values, so a label bought nothing and
// cost the Secret being rejected outright. Annotations have no such cap.
const LabelAPIToken = "boilerhouse.dev/api-token"

// Legacy label keys, still READ so tokens minted before the move keep
// authenticating (a live Secret outlives a rollout). Never written.
const (
	LabelTenant   = "boilerhouse.dev/tenant"
	LabelWorkload = "boilerhouse.dev/workload"
	LabelClaim    = "boilerhouse.dev/claim"
)

// Annotation keys holding non-label metadata on token Secrets.
const (
	AnnotationScopes    = "boilerhouse.dev/token-scopes"
	AnnotationExpiresAt = "boilerhouse.dev/token-expires-at"
	AnnotationTenant    = "boilerhouse.dev/token-tenant"
	AnnotationWorkload  = "boilerhouse.dev/token-workload"
	AnnotationClaim     = "boilerhouse.dev/token-claim"
)

// DataKey is the Secret.Data entry holding the hex-encoded token bytes.
const DataKey = "token"
