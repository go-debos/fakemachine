package fakemachine

import "runtime/debug"

const modulePath = "github.com/go-debos/fakemachine"

// Version returns the version of the fakemachine module built into the
// running program, as recorded by the go tool. This is a release such as
// "v0.0.14" when fakemachine is a dependency or was installed with
// "go install pkg@version", and since Go 1.24 a pseudo-version derived from
// the VCS tags for builds of fakemachine from a git checkout. It is "(devel)"
// when the go tool knows no version, such as for "go run" or a dependency
// replaced by a local directory, and "unknown" if the program carries no
// build information.
func Version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}

	return moduleVersion(info)
}

// moduleVersion looks up the version of the fakemachine module in info,
// whether it is the main module or a dependency.
func moduleVersion(info *debug.BuildInfo) string {
	mod := &info.Main
	if mod.Path != modulePath {
		mod = findDep(info.Deps)
	}
	if mod == nil {
		return "unknown"
	}

	if mod.Replace != nil {
		mod = mod.Replace
	}
	if mod.Version == "" {
		return "(devel)"
	}

	return mod.Version
}

func findDep(deps []*debug.Module) *debug.Module {
	for _, dep := range deps {
		if dep.Path == modulePath {
			return dep
		}
	}

	return nil
}
