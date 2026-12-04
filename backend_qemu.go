//go:build linux && (arm64 || amd64)

package fakemachine

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

type qemuBackend struct {
	machine *Machine
	// The backend specific options which have been set
	options map[string]string
}

func newQemuBackend(m *Machine) qemuBackend {
	return qemuBackend{machine: m, options: make(map[string]string)}
}

func (b qemuBackend) Name() string {
	return "qemu"
}

func (b qemuBackend) Supported() (bool, error) {
	if _, err := b.QemuPath(); err != nil {
		return false, err
	}

	return true, nil
}

// The backend specific options supported by the qemu and kvm backends. All
// of them are paths, which are stored as absolute paths so that the files
// used don't depend on the working directory at the time the machine starts.
var qemuOptions = []string{
	// Path to the kernel image to boot
	"kernel-path",
	// Path to the modules directory of the kernel to boot, named after
	// the kernel release; defaults to the directory containing
	// kernel-path if that is a modules directory
	"modules-path",
}

func (b qemuBackend) SetOption(key, value string) error {
	if !slices.Contains(qemuOptions, key) {
		return fmt.Errorf("unknown option, the backend supports %s", strings.Join(qemuOptions, ", "))
	}

	if value != "" {
		abs, err := filepath.Abs(value)
		if err != nil {
			return fmt.Errorf("failed to get absolute path of %s: %w", value, err)
		}
		value = abs
	}

	b.options[key] = value

	return nil
}

func (b qemuBackend) Options() (map[string]string, error) {
	kernelPath, err := b.KernelPath()
	if err != nil {
		return nil, err
	}

	moddir, err := b.ModulePath()
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"kernel-path":  kernelPath,
		"modules-path": moddir,
	}, nil
}

type qemuMachine struct {
	binary  string
	console string
	machine string
	/* Cpu to use for qemu backend if the architecture doesn't have a good default */
	qemuCPU string
}

var qemuMachines = map[Arch]qemuMachine{
	Amd64: {
		binary:  "qemu-system-x86_64",
		console: "ttyS0",
		machine: "pc",
		/* The default qemu64 cpu is x86-64-v1 only, which breaks distros
		 * built for x86-64-v2/v3 (e.g. RHEL 9/10, Ubuntu amd64v3). "max"
		 * exposes all features TCG can emulate (x86-64-v3 needs QEMU >= 7.2). */
		qemuCPU: "max",
	},
	Arm64: {
		binary:  "qemu-system-aarch64",
		console: "ttyAMA0",
		machine: "virt",
		/* The default cpu is a 32 bit one, which isn't very useful
		 * for 64 bit arm. There is no cpu setting for "minimal" 64
		 * bit linux capable processor. The only generic setting
		 * is "max", but that can be very slow to emulate. So pick
		 * a specific small cortex-a processor instead */
		qemuCPU: "cortex-a53",
	},
}

func (b qemuBackend) QemuPath() (string, error) {
	machine, ok := qemuMachines[b.machine.arch]
	if !ok {
		return "", fmt.Errorf("unsupported arch for qemu: %s", b.machine.arch)
	}

	path, err := exec.LookPath(machine.binary)
	if err != nil {
		return "", fmt.Errorf("failed to find qemu binary %s: %w", machine.binary, err)
	}

	return path, nil
}

// customModulePath returns the modules directory set by the modules-path
// option or, if unset, the directory containing the kernel set by the
// kernel-path option if it is a modules directory, as distributions install
// the kernel as vmlinuz within it; "" is returned otherwise.
func (b qemuBackend) customModulePath() string {
	options := b.options
	if moddir := options["modules-path"]; moddir != "" {
		return moddir
	}

	if kernelPath := options["kernel-path"]; kernelPath != "" {
		moddir := path.Dir(kernelPath)
		if _, err := os.Stat(path.Join(moddir, "modules.dep")); err == nil {
			return moddir
		}
	}

	return ""
}

func (b qemuBackend) KernelRelease() (string, error) {
	if moddir := b.customModulePath(); moddir != "" {
		if _, err := os.Stat(path.Join(moddir, "modules.dep")); err != nil {
			return "", fmt.Errorf("%s is not a kernel modules directory: %w", moddir, err)
		}

		return path.Base(moddir), nil
	}

	/* First try the kernel the current system is running, but if there are no
	 * modules for that try the latest from /lib/modules. The former works best
	 * for systems directly running fakemachine, the latter makes sense in docker
	 * environments */
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "", fmt.Errorf("failed to get kernel release: %w", err)
	}

	n := bytes.IndexByte(u.Release[:], 0)
	if n < 0 {
		n = len(u.Release)
	}
	release := string(u.Release[:n])

	moduleDir := path.Join("/lib/modules", release)
	if _, err := os.Stat(moduleDir); err == nil {
		return release, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("checking module directory %s: %w", moduleDir, err)
	}

	files, err := os.ReadDir("/lib/modules")
	if err != nil {
		return "", fmt.Errorf("listing /lib/modules: %w", err)
	}

	for _, v := range slices.Backward(files) {
		/* Ensure the kernel name starts with a digit, in order
		 * to filter out 'extramodules-ARCH' on ArchLinux */
		filename := v.Name()
		if len(filename) > 0 && filename[0] >= '0' && filename[0] <= '9' {
			return filename, nil
		}
	}

	return "", fmt.Errorf("kernel not found")
}

func (b qemuBackend) KernelPath() (string, error) {
	if kernelPath := b.options["kernel-path"]; kernelPath != "" {
		if _, err := os.Stat(kernelPath); err != nil {
			return "", fmt.Errorf("failed to stat kernel-path %s: %w", kernelPath, err)
		}

		return kernelPath, nil
	}

	/* First we look within the modules directory, as supported by
	 * various distributions - Arch, Fedora...
	 *
	 * ... perhaps because systemd requires it to allow hibernation
	 * https://github.com/systemd/systemd/commit/edda44605f06a41fb86b7ab8128dcf99161d2344
	 */
	moddir, err := b.ModulePath()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("failed to get kernel module path: %w", err)
	}
	if err == nil {
		kernelPath := path.Join(moddir, "vmlinuz")
		if _, err := os.Stat(kernelPath); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("failed to stat kernel path %s: %w", kernelPath, err)
			}
		} else {
			return kernelPath, nil
		}
	}

	/* Fall-back to the previous method and look in /boot */
	kernelRelease, err := b.KernelRelease()
	if err != nil {
		return "", err
	}

	kernelPath := path.Join("/boot", "vmlinuz-"+kernelRelease)
	if _, err := os.Stat(kernelPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("kernel not found at %s", kernelPath)
		}

		return "", fmt.Errorf("failed to stat kernel path %s: %w", kernelPath, err)
	}

	return kernelPath, nil
}

func (b qemuBackend) ModulePath() (string, error) {
	kernelRelease, err := b.KernelRelease()
	if err != nil {
		return "", err
	}

	moddir := "/lib/modules"
	if b.machine.mergedUsr {
		moddir = "/usr/lib/modules"
	}

	moddir = path.Join(moddir, kernelRelease)
	if custom := b.customModulePath(); custom != "" {
		moddir = custom
	}
	if _, err := os.Stat(moddir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("module directory not found at %s: %w", moddir, err)
		}

		return "", fmt.Errorf("stat %s: %w", moddir, err)
	}

	return moddir, nil
}

func (b qemuBackend) UdevRules() []string {
	udevRules := []string{}

	// create symlink under /dev/disk/by-fakemachine-label/ for each virtual image
	for i, img := range b.machine.images {
		suffix := diskSuffix(i)
		udevRules = append(udevRules,
			fmt.Sprintf(`KERNEL=="vd%s", SYMLINK+="disk/by-fakemachine-label/%s"`, suffix, img.label),
			fmt.Sprintf(`KERNEL=="vd%s[0-9]*", SYMLINK+="disk/by-fakemachine-label/%s-part%%n"`, suffix, img.label))
	}

	return udevRules
}

func (b qemuBackend) JobOutputTTY() string {
	// By default we send job output to the second virtio console,
	// reserving /dev/ttyS0 for boot messages (which we ignore)
	// and /dev/hvc0 for possible use by systemd as a getty
	// (which we also ignore).
	// If we are debugging, mix job output into the normal
	// console messages instead, so we can see both.
	if b.machine.showBoot {
		return "/dev/console"
	}

	return "/dev/hvc0"
}

func (b qemuBackend) MountParameters(_ mountPoint) (string, []string) {
	return "9p", []string{"trans=virtio", "version=9p2000.L", "cache=loose", "msize=262144"}
}

func (b qemuBackend) InitModules() []string {
	return []string{"virtio_pci", "virtio_console", "9pnet_virtio", "9p"}
}

func (b qemuBackend) InitStaticVolumes() []mountPoint {
	return []mountPoint{}
}

func (b qemuBackend) Start() (bool, error) {
	return b.StartQemu(false)
}

func (b qemuBackend) StartQemu(kvm bool) (bool, error) {
	m := b.machine
	qemuMachine := qemuMachines[m.arch]

	kernelPath, err := b.KernelPath()
	if err != nil {
		return false, err
	}
	memory := fmt.Sprintf("%d", m.memory)
	numcpus := fmt.Sprintf("%d", m.numcpus)
	qemuargs := []string{
		qemuMachine.binary,
		"-smp", numcpus,
		"-m", memory,
		"-kernel", kernelPath,
		"-initrd", m.initrdpath,
		"-display", "none",
		"-netdev", "user,id=net0",
		/* fakemachine boots the kernel directly, so the NIC's iPXE
		 * option ROM is never used. Don't load it, so qemu doesn't
		 * fail when the ROM isn't installed. */
		"-device", "virtio-net-pci,netdev=net0,romfile=",
		"-no-reboot",
	}

	if kvm {
		qemuargs = append(qemuargs,
			"-cpu", "host",
			"-enable-kvm")
	} else if qemuMachine.qemuCPU != "" {
		qemuargs = append(qemuargs, "-cpu", qemuMachine.qemuCPU)
	}

	qemuargs = append(qemuargs, "-machine", qemuMachine.machine)
	console := fmt.Sprintf("console=%s", qemuMachine.console)
	kernelargs := []string{
		console, "panic=-1",
		"plymouth.enable=0",
		"systemd.unit=fakemachine.service",
	}

	if m.showBoot {
		// Create a character device representing our stdio
		// file descriptors, and connect the emulated serial
		// port (which is the console device for the BIOS,
		// Linux and systemd, and is also connected to the
		// fakemachine script) to that device
		qemuargs = append(qemuargs,
			"-chardev", "stdio,id=for-ttyS0,signal=off",
			"-serial", "chardev:for-ttyS0")
		kernelargs = append(kernelargs, "loglevel=7")
	} else {
		qemuargs = append(qemuargs,
			// Create the bus for virtio consoles
			"-device", "virtio-serial",
			// Create /dev/ttyS0 to be the VM console, but
			// ignore anything written to it, so that it
			// doesn't corrupt our terminal
			"-chardev", "null,id=for-ttyS0",
			"-serial", "chardev:for-ttyS0",
			// Connect the fakemachine script to our stdio
			// file descriptors
			"-chardev", "stdio,id=for-hvc0,signal=off",
			"-device", "virtconsole,chardev=for-hvc0")
	}

	for _, point := range m.mounts {
		qemuargs = append(qemuargs, "-virtfs",
			fmt.Sprintf("local,mount_tag=%s,path=%s,security_model=none,multidevs=remap",
				point.label, point.hostDirectory))
	}

	for i, img := range m.images {
		qemuargs = append(qemuargs, "-drive",
			fmt.Sprintf("file=%s,if=none,format=raw,cache=unsafe,id=drive-virtio-disk%d", img.path, i))
		qemuargs = append(qemuargs, "-device",
			fmt.Sprintf("virtio-blk-pci,drive=drive-virtio-disk%d,id=virtio-disk%d,serial=%s,logical_block_size=%d,physical_block_size=%d",
				i, i, img.label, m.sectorSize, m.sectorSize))
	}

	qemuargs = append(qemuargs, "-append", strings.Join(kernelargs, " "))

	pa := os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	}

	qemubin, err := b.QemuPath()
	if err != nil {
		return false, err
	}

	p, err := os.StartProcess(qemubin, qemuargs, &pa)
	if err != nil {
		return false, fmt.Errorf("failed to start qemu process: %w", err)
	}

	// wait for kvm process to exit
	pstate, err := p.Wait()
	if err != nil {
		return false, fmt.Errorf("error waiting for qemu process: %w", err)
	}

	return pstate.Success(), nil
}

type kvmBackend struct {
	qemuBackend
}

func newKvmBackend(m *Machine) kvmBackend {
	return kvmBackend{newQemuBackend(m)}
}

func (b kvmBackend) Name() string {
	return "kvm"
}

func (b kvmBackend) Supported() (bool, error) {
	kvmDevice, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("failed to open /dev/kvm: %w", err)
	}
	if err := kvmDevice.Close(); err != nil {
		return false, fmt.Errorf("failed to close /dev/kvm: %w", err)
	}

	return b.qemuBackend.Supported()
}

func (b kvmBackend) Start() (bool, error) {
	return b.StartQemu(true)
}
