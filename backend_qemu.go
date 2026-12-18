//go:build linux && (arm64 || amd64)

package fakemachine

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

type qemuBackend struct {
	machine *Machine
}

func newQemuBackend(m *Machine) qemuBackend {
	return qemuBackend{machine: m}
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

func (b qemuBackend) KernelRelease() (string, error) {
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

	// Keep a copy of everything written to the serial console so a guest
	// kernel panic can be detected once qemu exits. With panic=-1 and
	// -no-reboot qemu exits successfully on a panic, so the exit status
	// alone can't tell it apart from a clean shutdown.
	//
	// With showBoot the command's output also goes to the serial console,
	// so a command that prints the kernel panic marker itself is reported
	// as a guest kernel panic. This is accepted: commands aren't expected
	// to print the marker, and keeping kernel messages apart from command
	// output would need a second console, which not every emulated
	// machine provides.
	consoleLog := path.Join(path.Dir(m.initrdpath), "console.log")
	consoleLogOpt := ",logfile=" + strings.ReplaceAll(consoleLog, ",", ",,")

	if m.showBoot {
		// Create a character device representing our stdio
		// file descriptors, and connect the emulated serial
		// port (which is the console device for the BIOS,
		// Linux and systemd, and is also connected to the
		// fakemachine script) to that device
		qemuargs = append(qemuargs,
			"-chardev", "stdio,id=for-ttyS0,signal=off"+consoleLogOpt,
			"-serial", "chardev:for-ttyS0")
		kernelargs = append(kernelargs, "loglevel=7")
	} else {
		qemuargs = append(qemuargs,
			// Create the bus for virtio consoles
			"-device", "virtio-serial",
			// Create /dev/ttyS0 to be the VM console, but
			// only log anything written to it, so that it
			// doesn't corrupt our terminal
			"-chardev", "null,id=for-ttyS0"+consoleLogOpt,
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

	msg, err := guestKernelPanic(consoleLog)
	if err != nil {
		return false, fmt.Errorf("error reading guest console log: %w", err)
	}
	if msg != "" {
		return false, fmt.Errorf("guest kernel panic: %s", msg)
	}

	// The initscript reports a failure on the serial console before it
	// powers off, which qemu also treats as a clean shutdown. Without
	// showBoot that message is otherwise lost if the job output console is
	// missing, so return it as an error. With showBoot the message is
	// already shown on the terminal, and the command's output shares the
	// serial console, so a line starting with the marker (such as the
	// command wrapper's out-of-memory hint) can't be told apart from an
	// initscript failure; the log isn't scanned for it then.
	if !m.showBoot {
		msg, err = guestInitFailure(consoleLog)
		if err != nil {
			return false, fmt.Errorf("error reading guest console log: %w", err)
		}
		if msg != "" {
			return false, fmt.Errorf("guest init failed: %s", msg)
		}
	}

	return pstate.Success(), nil
}

// initFailureMarker is the prefix of the lines the initscript writes to the
// console when it fails.
const initFailureMarker = "fakemachine: "

// guestInitFailure scans a guest console log for a failure reported by the
// initscript and returns the first such line, or an empty string if there is
// none. Only lines starting with the marker match, so kernel messages that
// mention it aren't mistaken for an initscript failure. A missing log is not
// an error, as it just means the guest never wrote to the console.
func guestInitFailure(consoleLog string) (string, error) {
	//nolint:gosec // consoleLog is created by fakemachine in its own tmpdir.
	f, err := os.Open(consoleLog)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to open console log: %w", err)
	}

	// The log is only read, so a close error can't lose any data.
	defer func() { _ = f.Close() }()

	// Read the log in chunks like guestKernelPanic does, but only the
	// first chunk of a line can start with the marker.
	reader := bufio.NewReaderSize(f, consoleLogChunkSize)
	lineStart := true
	for {
		chunk, isPrefix, err := reader.ReadLine()
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("failed to read console log: %w", err)
		}

		if lineStart && bytes.HasPrefix(chunk, []byte(initFailureMarker)) {
			// A message longer than a chunk is cut short.
			return strings.TrimRight(string(chunk), "\r"), nil
		}
		lineStart = !isPrefix
	}
}

// kernelPanicMarker is the prefix the kernel prints when it panics.
const kernelPanicMarker = "Kernel panic - not syncing"

// guestKernelPanic scans a guest console log for a kernel panic and returns
// the panic message, or an empty string if the guest didn't panic. A missing
// log is not an error, as it just means the guest never wrote to the console.
func guestKernelPanic(consoleLog string) (string, error) {
	//nolint:gosec // consoleLog is created by fakemachine in its own tmpdir.
	f, err := os.Open(consoleLog)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to open console log: %w", err)
	}

	// The log is only read, so a close error can't lose any data.
	defer func() { _ = f.Close() }()

	// Read the log in chunks of at most consoleLogChunkSize bytes, so lines
	// of any length can be scanned. The end of the previous chunk of a long
	// line is kept, so a marker split across two chunks is still found.
	reader := bufio.NewReaderSize(f, consoleLogChunkSize)
	marker := []byte(kernelPanicMarker)
	var carry []byte
	for {
		chunk, isPrefix, err := reader.ReadLine()
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("failed to read console log: %w", err)
		}

		buf := chunk
		if len(carry) > 0 {
			carry = append(carry, chunk...)
			buf = carry
		}
		if i := bytes.Index(buf, marker); i >= 0 {
			// Drop any printk timestamp before the marker. A message
			// longer than a chunk is cut short.
			return strings.TrimRight(string(buf[i:]), "\r"), nil
		}

		carry = nil
		if isPrefix {
			keep := min(len(buf), len(marker)-1)
			carry = append(carry, buf[len(buf)-keep:]...)
		}
	}
}

// consoleLogChunkSize is the most the console log scanners read of a line at
// once.
const consoleLogChunkSize = 64 * 1024

type kvmBackend struct {
	qemuBackend
}

func newKvmBackend(m *Machine) kvmBackend {
	return kvmBackend{qemuBackend{machine: m}}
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
