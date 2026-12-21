package operator

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"
)

const (
	// defaultClaimWorkers is how many claims the claim controller reconciles at
	// once. Reconciles of the same claim never overlap; different claims do.
	defaultClaimWorkers = 8

	// defaultClaimReconcileTimeout bounds one reconcile of one claim. It is above
	// the release path's worst case: every extract attempt running to
	// defaultSnapshotExecTimeout, plus the backoff between them.
	defaultClaimReconcileTimeout = 60 * time.Minute

	// defaultSnapshotExecTimeout bounds one exec into a pod that has no deadline
	// of its own. An 8 GiB archive (defaultMaxSnapshotBytes) fits at about 10 MB/s.
	defaultSnapshotExecTimeout = 15 * time.Minute
)

// ParseClaimWorkers reads the claim worker count. Unset, unreadable or below 1
// means the default.
func ParseClaimWorkers(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 {
		return defaultClaimWorkers
	}
	return n
}

// ParseClaimReconcileTimeout reads the per-reconcile bound (a Go duration such
// as "45m"). Unset, unreadable or not positive means the default.
func ParseClaimReconcileTimeout(v string) time.Duration {
	return parsePositiveDuration(v, defaultClaimReconcileTimeout)
}

// ParseSnapshotExecTimeout reads the per-exec bound (a Go duration such as
// "10m"). Unset, unreadable or not positive means the default.
func ParseSnapshotExecTimeout(v string) time.Duration {
	return parsePositiveDuration(v, defaultSnapshotExecTimeout)
}

func parsePositiveDuration(v string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		return def
	}
	return d
}

// ClaimShard is the slice of claims one operator replica reconciles. Claims are
// split by a hash of namespace/name, so each claim belongs to exactly one shard.
// Count 1 (the default) means one shard that owns every claim.
type ClaimShard struct {
	Index int
	Count int
}

// ParseClaimShard reads CLAIM_SHARDS and CLAIM_SHARD. Both unset means one shard
// that owns every claim. Any other value must name a real shard: a replica that
// quietly fell back to one shard would take the single operator's lease and
// reconcile every claim alongside the real shards.
func ParseClaimShard(count, index string) (ClaimShard, error) {
	count, index = strings.TrimSpace(count), strings.TrimSpace(index)
	n := 1
	if count != "" {
		v, err := strconv.Atoi(count)
		if err != nil || v < 1 {
			return ClaimShard{}, fmt.Errorf("CLAIM_SHARDS=%q: must be a whole number, 1 or more", count)
		}
		n = v
	}
	if index == "" {
		if n > 1 {
			return ClaimShard{}, fmt.Errorf("CLAIM_SHARD must be set when CLAIM_SHARDS=%d", n)
		}
		return ClaimShard{Index: 0, Count: 1}, nil
	}
	i, err := strconv.Atoi(index)
	if err != nil || i < 0 || i >= n {
		return ClaimShard{}, fmt.Errorf("CLAIM_SHARD=%q: must be 0 to %d when CLAIM_SHARDS=%d", index, n-1, n)
	}
	return ClaimShard{Index: i, Count: n}, nil
}

// Owns reports whether the claim namespace/name belongs to this shard.
func (s ClaimShard) Owns(namespace, name string) bool {
	if s.Count <= 1 {
		return true
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(namespace + "/" + name))
	return int(h.Sum32()%uint32(s.Count)) == s.Index
}

// Primary reports whether this shard also runs the controllers that are not
// sharded (workloads, pools, triggers).
func (s ClaimShard) Primary() bool { return s.Index == 0 }

// LeaderElectionID is the lease this shard's replicas compete for. One shard
// keeps base, the single operator's lease.
func (s ClaimShard) LeaderElectionID(base string) string {
	if s.Count <= 1 {
		return base
	}
	return fmt.Sprintf("%s-shard-%d", base, s.Index)
}
