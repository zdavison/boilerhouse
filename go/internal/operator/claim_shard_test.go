package operator

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaimShard_EveryClaimHasExactlyOneOwner(t *testing.T) {
	const shards = 4
	perShard := make([]int, shards)
	for c := 0; c < 1000; c++ {
		name := fmt.Sprintf("claim-%d", c)
		owners := 0
		for i := 0; i < shards; i++ {
			if (ClaimShard{Index: i, Count: shards}).Owns("tenants", name) {
				owners++
				perShard[i]++
			}
		}
		assert.Equal(t, 1, owners, name)
	}
	for i, n := range perShard {
		assert.Greater(t, n, 150, "shard %d gets a fair share", i)
	}
}

func TestClaimShard_SingleShardIsTodaysOperator(t *testing.T) {
	for _, env := range [][2]string{{"", ""}, {"1", ""}, {"1", "0"}, {"", "0"}} {
		s, err := ParseClaimShard(env[0], env[1])
		require.NoError(t, err, "CLAIM_SHARDS=%q CLAIM_SHARD=%q", env[0], env[1])
		assert.True(t, s.Owns("any", "claim"))
		assert.True(t, s.Primary())
		assert.Equal(t, "boilerhouse-operator", s.LeaderElectionID("boilerhouse-operator"))
	}
}

func TestParseClaimShard(t *testing.T) {
	s, err := ParseClaimShard("3", "1")
	require.NoError(t, err)
	assert.Equal(t, ClaimShard{Index: 1, Count: 3}, s)
	assert.False(t, s.Primary())
	assert.Equal(t, "boilerhouse-operator-shard-1", s.LeaderElectionID("boilerhouse-operator"))
}

// A bad value stops the operator rather than falling back to one shard, which
// would reconcile every claim alongside the real shards.
func TestParseClaimShard_RejectsInvalidConfig(t *testing.T) {
	for _, env := range [][2]string{
		{"0", "0"},   // no shards
		{"two", "1"}, // not a number
		{"3", ""},    // index missing
		{"3", "3"},   // index out of range
		{"3", "-1"},  // index out of range
		{"3", "x"},   // index not a number
		{"", "1"},    // index out of range for the default single shard
	} {
		_, err := ParseClaimShard(env[0], env[1])
		assert.Error(t, err, "CLAIM_SHARDS=%q CLAIM_SHARD=%q", env[0], env[1])
	}
}
