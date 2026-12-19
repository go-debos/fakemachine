package fakemachine

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVersion(t *testing.T) {
	t.Parallel()

	// Which version is reported depends on how the tests were built, for
	// example "unknown" in GOPATH mode.
	require.NotEmpty(t, Version())
}

func TestModuleVersion(t *testing.T) {
	t.Parallel()

	other := debug.Module{Path: "example.com/other", Version: "v9.9.9"}
	dep := func(version string, replace *debug.Module) debug.BuildInfo {
		return debug.BuildInfo{
			Main: other,
			Deps: []*debug.Module{
				{Path: "example.com/dep", Version: "v8.8.8"},
				{Path: modulePath, Version: version, Replace: replace},
			},
		}
	}

	tests := []struct {
		name string
		info debug.BuildInfo
		want string
	}{
		{"main module", debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: "v0.0.15"}}, "v0.0.15"},
		{"main module without a version", debug.BuildInfo{Main: debug.Module{Path: modulePath}}, "(devel)"},
		{"dependency", dep("v0.0.14", nil), "v0.0.14"},
		{
			"dependency replaced by another version",
			dep("v0.0.14", &debug.Module{Path: "example.com/fork", Version: "v0.0.16"}),
			"v0.0.16",
		},
		{
			"dependency replaced by a local directory",
			dep("v0.0.14", &debug.Module{Path: "../fakemachine"}),
			"(devel)",
		},
		{"not a dependency", debug.BuildInfo{Main: other}, "unknown"},
		{"GOPATH mode", debug.BuildInfo{}, "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, moduleVersion(&tt.info))
		})
	}
}

func TestVersionInjected(t *testing.T) {
	// Not parallel, as it changes the injected version for the package.
	saved := version
	t.Cleanup(func() { version = saved })

	version = "0.0.15-1"
	require.Equal(t, "0.0.15-1", Version())
}
