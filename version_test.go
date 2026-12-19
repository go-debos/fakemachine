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

func TestVersionInjected(t *testing.T) {
	// Not parallel, as it changes the injected version for the package.
	saved := version
	t.Cleanup(func() { version = saved })

	version = "0.0.15-1"
	require.Equal(t, "0.0.15-1", Version())
}
