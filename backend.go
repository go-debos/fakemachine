//go:build linux

// Package fakemachine runs commands inside a minimal virtual machine that
// boots the host's kernel and shares the host's /usr, so tools that need root
// privileges (mounting, loop devices, chroots, ...) can be run as an
// unprivileged user.
package fakemachine

import (
	"fmt"
)

// List of backends in order of their priority in the "auto" algorithm.
func implementedBackends(m *Machine) []backend {
	return []backend{
		newKvmBackend(m),
		newQemuBackend(m),
	}
}

// BackendNames returns the names accepted by NewMachineWithBackend: "auto"
// followed by each implemented backend in the order "auto" tries them.
func BackendNames() []string {
	names := []string{"auto"}

	for _, backend := range implementedBackends(nil) {
		names = append(names, backend.Name())
	}

	return names
}

/* The "auto" backend loops through each backend, starting with the lowest order.
 * The backend is created and checked if the creation was successful (i.e. it is
 * supported on this machine). If so, that backend is used for the fakemachine. If
 * unsuccessful, the next backend is created until no more backends remain then
 * an error is thrown explaining why each backend was unsuccessful.
 */
func newBackend(name string, m *Machine) (backend, error) {
	backends := implementedBackends(m)
	var b backend
	var err error

	if name == "auto" {
		for _, backend := range backends {
			backendName := backend.Name()

			b, backendErr := newBackend(backendName, m)
			if backendErr != nil {
				/* Append the error to any existing backend creation error(s).
				 * Since we cannot join errors together in golang <1.20, instead
				 * join the error messages strings and return that as a new error.
				 */
				if err != nil {
					err = fmt.Errorf("%v, %v", err.Error(), backendErr.Error())
				} else {
					err = backendErr
				}

				continue
			}

			return b, nil
		}

		return nil, err
	}

	// find backend by name
	for _, backend := range backends {
		if backend.Name() == name {
			b = backend
		}
	}
	if b == nil {
		return nil, fmt.Errorf("%s backend does not exist", name)
	}

	// check backend is supported
	if supported, err := b.Supported(); !supported {
		return nil, fmt.Errorf("%s backend not supported: %w", name, err)
	}

	return b, nil
}

type backend interface {
	// The name of the backend
	Name() string

	// Whether the backend is supported on this machine; if the backend is
	// not supported then the error contains a user-facing reason
	Supported() (bool, error)

	// Set the backend specific option key to value; an error is returned if
	// the backend does not support the option or rejects the value
	SetOption(key, value string) error

	// The backend specific options mapped to the values the backend uses,
	// e.g. the path of the host kernel when no kernel-path is set
	Options() (map[string]string, error)

	// Get kernel release version
	KernelRelease() (string, error)

	// The path to the kernel
	KernelPath() (kernelPath string, err error)

	// The path to the modules; "" if InitModules is empty and no modules
	// are needed
	ModulePath() (moddir string, err error)

	// A list of udev rules
	UdevRules() []string

	// The tty used for the job output
	JobOutputTTY() string

	// The parameters used to mount a specific volume into the machine
	MountParameters(mount mountPoint) (fstype string, options []string)

	// A list of modules to be added to initrd and probed in the initscript
	InitModules() []string

	// A list of additional volumes which should mounted in the initscript
	InitStaticVolumes() []mountPoint

	// Start an instance of the backend
	Start() (bool, error)
}
