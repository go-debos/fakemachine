package fakemachine

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVersion(t *testing.T) {
	t.Parallel()

	// Test binaries are not stamped with a version, but they do carry the
	// build information of the main module.
	require.NotEmpty(t, Version())
	require.NotEqual(t, "unknown", Version())
}
