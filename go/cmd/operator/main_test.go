package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An empty WATCH_NAMESPACES keeps the cluster-wide cache, so a deployment that
// sets nothing behaves exactly as it did before the option existed.
func TestCacheOptions_EmptyStaysClusterWide(t *testing.T) {
	for _, in := range []string{"", "   ", ",", " , ,, "} {
		opts := cacheOptions(in)
		assert.Nil(t, opts.DefaultNamespaces, "input %q must leave the cache cluster-wide", in)
	}
}

func TestCacheOptions_ScopesToNamedNamespaces(t *testing.T) {
	opts := cacheOptions("boilerhouse")
	require.NotNil(t, opts.DefaultNamespaces)
	require.Len(t, opts.DefaultNamespaces, 1)
	_, ok := opts.DefaultNamespaces["boilerhouse"]
	assert.True(t, ok)
}

func TestCacheOptions_TrimsAndDropsBlanks(t *testing.T) {
	opts := cacheOptions(" boilerhouse , tenants ,, ")
	require.Len(t, opts.DefaultNamespaces, 2)
	_, ok := opts.DefaultNamespaces["boilerhouse"]
	assert.True(t, ok)
	_, ok = opts.DefaultNamespaces["tenants"]
	assert.True(t, ok)
}
