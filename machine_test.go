package fakemachine

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	writerhelper "github.com/go-debos/fakemachine/cpio"
	"github.com/stretchr/testify/require"
	cpio "github.com/surma/gocpio"
)

var (
	backendName    string
	backendOptions = map[string]string{}
	testArg        string
)

//nolint:gochecknoinits // Injects additional command-line flags to unit tests.
func init() {
	flag.StringVar(&backendName, "backend", "auto", "Fakemachine backend to use")
	flag.Func("backend-option", "Backend specific option to set on every machine (use KEY:VALUE syntax, may be repeated)", func(option string) error {
		key, value, found := strings.Cut(option, ":")
		if !found {
			return fmt.Errorf("backend option %q isn't in KEY:VALUE syntax", option)
		}
		backendOptions[key] = value

		return nil
	})
	flag.StringVar(&testArg, "testarg", "", "Test specific argument")
}

func CreateMachine(t *testing.T) *Machine {
	t.Helper()
	machine, err := NewMachineWithBackend(backendName)
	require.NoError(t, err)
	machine.SetNumCPUs(2)

	for key, value := range backendOptions {
		require.NoError(t, machine.SetBackendOption(key, value))
	}

	return machine
}

// createVirtiofsMachine creates a machine sharing its volumes over virtiofs.
func createVirtiofsMachine(t *testing.T) *Machine {
	t.Helper()
	m := CreateMachine(t)
	require.NoError(t, m.SetBackendOption("mount", "virtiofs"))

	return m
}

func TestSuccessfulCommand(t *testing.T) {
	m := CreateMachine(t)

	exitcode, err := m.Run("ls /")
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestCommandNotFound(t *testing.T) {
	m := CreateMachine(t)

	exitcode, err := m.Run("/a/b/c /")
	require.NoError(t, err)
	require.Equal(t, 127, exitcode)
}

func TestNetworkDNS(t *testing.T) {
	m := CreateMachine(t)

	exitcode, err := m.Run("getent hosts deb.debian.org")
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestImage(t *testing.T) {
	m := CreateMachine(t)

	_, err := m.CreateImage("test.img", 1024*1024)
	require.NoError(t, err)
	exitcode, err := m.Run("test -b /dev/disk/by-fakemachine-label/fakedisk-0")
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func AssertSectorSize(t *testing.T, sectorsize int) {
	t.Helper()
	if InMachine() {
		for _, bstype := range []string{"physical", "logical"} {
			device := "vda"
			path := "/sys/block/" + device + "/queue/" + bstype + "_block_size"

			//nolint:gosec // path refers to a test-controlled temporary file.
			data, err := os.ReadFile(path)
			require.NoError(t, err)

			sz, err := strconv.Atoi(strings.TrimSpace(string(data)))
			require.NoError(t, err)

			require.Equal(t, sectorsize, sz)
		}

		return
	}

	m := CreateMachine(t)
	m.SetSectorSize(sectorsize)
	_, err := m.CreateImage("test-"+strconv.Itoa(sectorsize)+"-sector-size.img", 1024*1024)
	require.NoError(t, err)

	testName := ""
	switch sectorsize {
	case 512:
		testName = "TestImage512SectorSize"
	case 4096:
		testName = "TestImage4kSectorSize"
	default:
		t.Fatalf("Unhandled sector size %d", sectorsize)
	}

	exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", testName, backendName})
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestImage512SectorSize(t *testing.T) {
	AssertSectorSize(t, 512)
}

func TestImage4kSectorSize(t *testing.T) {
	AssertSectorSize(t, 4096)
}

func AssertMount(t *testing.T, mountpoint, fstype string) {
	t.Helper()
	m, err := os.Open("/proc/self/mounts")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, m.Close())
	}()

	mtab := bufio.NewReader(m)

	for {
		line, err := mtab.ReadString('\n')
		if err == io.EOF {
			require.Fail(t, "mountpoint not found")

			break
		}
		require.NoError(t, err)

		fields := strings.Fields(line)
		if fields[1] == mountpoint {
			require.Equal(t, fstype, fields[2])

			return
		}
	}
}

func TestScratchTmp(t *testing.T) {
	if InMachine() {
		AssertMount(t, "/scratch", "tmpfs")

		return
	}

	m := CreateMachine(t)

	exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", "TestScratchTmp"})
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestScratchDisk(t *testing.T) {
	if InMachine() {
		AssertMount(t, "/scratch", "ext4")

		return
	}

	m := CreateMachine(t)
	m.SetScratch(1024*1024*1024, "")

	exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", "TestScratchDisk"})
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

// maxDirOffset returns the largest directory offset reported by getdents for
// the entries of the given directory.
func maxDirOffset(t *testing.T, dir string) uint64 {
	t.Helper()
	//nolint:gosec // dir refers to a test-controlled temporary directory.
	f, err := os.Open(dir)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, f.Close())
	}()

	var maxOff uint64
	buf := make([]byte, 4096)
	for {
		n, err := syscall.ReadDirent(int(f.Fd()), buf)
		require.NoError(t, err)
		if n == 0 {
			break
		}

		// struct linux_dirent64: d_ino (8), d_off (8), d_reclen (2), ...
		for pos := 0; pos < n; {
			off := binary.NativeEndian.Uint64(buf[pos+8:])
			maxOff = max(maxOff, off)
			pos += int(binary.NativeEndian.Uint16(buf[pos+16:]))
		}
	}

	return maxOff
}

func TestScratch32BitCompatible(t *testing.T) {
	if InMachine() {
		AssertMount(t, "/scratch", "ext4")

		// Use enough entries for the directory to span multiple blocks,
		// which is when ext4 would index it and report hashes as offsets.
		t.Setenv("TMPDIR", "/scratch")
		dir := t.TempDir()
		for i := range 1000 {
			//nolint:gosec // path refers to a test-controlled temporary file.
			f, err := os.Create(filepath.Join(dir, "entry-"+strconv.Itoa(i)))
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}

		require.LessOrEqual(t, maxDirOffset(t, dir), uint64(math.MaxInt32))

		return
	}

	m := CreateMachine(t)
	m.SetScratch(1024*1024*1024, "")
	m.SetScratchFilesystem32BitCompatible(true)

	exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", "TestScratch32BitCompatible"})
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestMemory(t *testing.T) {
	m := CreateMachine(t)

	m.SetMemory(1024)
	// Nasty hack, this gets a chunk of shell script inserted in the wrapper script
	// which is not really what fakemachine expects but seems good enough for
	// testing
	command := `
MEM=$(grep MemTotal /proc/meminfo  | awk ' { print $2 } ' )
# MemTotal is usable ram, not physical ram so accept a range
if [ ${MEM} -lt 900000 -o ${MEM} -gt 1024000 ] ; then
  exit 1
fi
`
	exitcode, err := m.Run(command)
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestSpawnMachine(t *testing.T) {
	if InMachine() {
		t.Log("Running in the machine")

		return
	}

	m := CreateMachine(t)

	exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", "TestSpawnMachine"})
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestImageLabel(t *testing.T) {
	if InMachine() {
		t.Log("Running in the machine")
		devices := flag.Args()
		require.Len(t, devices, 2, "Only expected two devices")

		autolabel := devices[0]
		labeled := devices[1]

		info, err := os.Stat(autolabel)
		require.NoError(t, err)
		require.Equal(t, os.ModeDevice, info.Mode()&os.ModeType, "Expected a device")

		info, err = os.Stat(labeled)
		require.NoError(t, err)
		require.Equal(t, os.ModeDevice, info.Mode()&os.ModeType, "Expected a device")

		return
	}

	m := CreateMachine(t)
	autolabel, err := m.CreateImage("test-autolabel.img", 1024*1024)
	require.NoError(t, err)

	labeled, err := m.CreateImageWithLabel("test-labeled.img", 1024*1024, "test-labeled")
	require.NoError(t, err)

	exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", "TestImageLabel", autolabel, labeled})
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestVolumes(t *testing.T) {
	if InMachine() {
		t.Log("Running in the machine")

		return
	}

	/* Try to mount a non-existent file into the machine */
	m := CreateMachine(t)
	m.AddVolume("random_directory_never_exists")

	exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", "TestVolumes"})
	require.Equal(t, -1, exitcode)
	require.Error(t, err)

	/* Try to mount a device file into the machine */
	m = CreateMachine(t)
	m.AddVolume("/dev/zero")

	exitcode, err = m.RunInMachineWithArgs([]string{"-test.run", "TestVolumes"})
	require.Equal(t, -1, exitcode)
	require.Error(t, err)

	/* Try to mount a volume with whitespace into the machine */
	m = CreateMachine(t)
	m.AddVolumeAt("/dev", "/dev ices")

	exitcode, err = m.RunInMachineWithArgs([]string{"-test.run", "TestVolumes"})
	require.Equal(t, -1, exitcode)
	require.Error(t, err)
}

func TestVolumeFileOperations(t *testing.T) {
	if InMachine() {
		dir := "/test-volume"

		/* ftruncate on an unlinked file, as done by tempfile users such
		 * as bmaptool (#179) */
		f, err := os.CreateTemp(dir, "unlinked")
		require.NoError(t, err)
		require.NoError(t, os.Remove(f.Name()))
		require.NoError(t, f.Truncate(1024))
		require.NoError(t, f.Close())

		/* Large writes used to fail with EAGAIN (#210) */
		f, err = os.Create(filepath.Join(dir, "large"))
		require.NoError(t, err)
		buf := make([]byte, 100*1024*1024)
		for range 10 {
			_, err = f.Write(buf)
			require.NoError(t, err)
		}
		require.NoError(t, f.Close())

		/* Changing ownership has to work even if the host side can't
		 * actually do so */
		require.NoError(t, os.Chown(filepath.Join(dir, "large"), 1234, 1234))

		return
	}

	/* These fail over 9p */
	m := createVirtiofsMachine(t)
	m.AddVolumeAt(t.TempDir(), "/test-volume")

	exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", "TestVolumeFileOperations"})
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestVolumeXattrs(t *testing.T) {
	const name = "user.fakemachine"

	if InMachine() {
		file := "/test-volume/guest"
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		require.NoError(t, syscall.Setxattr(file, name, []byte("guest"), 0))

		buf := make([]byte, 64)
		n, err := syscall.Getxattr("/test-volume/host", name, buf)
		require.NoError(t, err)
		require.Equal(t, "host", string(buf[:n]))

		return
	}

	/* 9p passes user.* attributes through, virtiofs has to as well */
	for _, mount := range qemuMountTypes {
		t.Run(mount, func(t *testing.T) {
			dir := t.TempDir()
			host := filepath.Join(dir, "host")
			require.NoError(t, os.WriteFile(host, nil, 0o600))
			if err := syscall.Setxattr(host, name, []byte("host"), 0); err != nil {
				t.Skipf("Host directory doesn't support user extended attributes: %v", err)
			}

			m := CreateMachine(t)
			require.NoError(t, m.SetBackendOption("mount", mount))
			m.AddVolumeAt(dir, "/test-volume")

			exitcode, err := m.RunInMachineWithArgs([]string{"-test.run", "^TestVolumeXattrs$"})
			require.NoError(t, err)
			require.Equal(t, 0, exitcode)

			buf := make([]byte, 64)
			n, err := syscall.Getxattr(filepath.Join(dir, "guest"), name, buf)
			require.NoError(t, err)
			require.Equal(t, "guest", string(buf[:n]))
		})
	}
}

func TestLongTmpdir(t *testing.T) {
	/* Unix socket paths can't be longer than 107 bytes, the machine has to
	 * start even if the temporary directory is too deep for the virtiofsd
	 * sockets */
	tmpdir := filepath.Join(t.TempDir(), strings.Repeat("a", 100))
	require.NoError(t, os.Mkdir(tmpdir, 0o700))
	t.Setenv("TMPDIR", tmpdir)

	m := createVirtiofsMachine(t)

	exitcode, err := m.Run("true")
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestDiskSuffix(t *testing.T) {
	cases := []struct {
		i    int
		want string
	}{
		{0, "a"},
		{1, "b"},
		{25, "z"},
		{26, "aa"},
		{27, "ab"},
		{51, "az"},
		{52, "ba"},
		{701, "zz"},
		{702, "aaa"},
	}
	for _, c := range cases {
		require.Equal(t, c.want, diskSuffix(c.i), "diskSuffix(%d)", c.i)
	}
}

func TestRunning(t *testing.T) {
	m := CreateMachine(t)
	require.False(t, m.Running())

	exitcode, err := m.Run("true")
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
	require.False(t, m.Running())
}

func TestBackendOptionUnknown(t *testing.T) {
	m := CreateMachine(t)

	before, err := m.BackendOptions()
	require.NoError(t, err)

	require.Error(t, m.SetBackendOption("does-not-exist", "value"))

	after, err := m.BackendOptions()
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestBackendOptionWhileRunning(t *testing.T) {
	m := CreateMachine(t)
	m.running.Store(true)

	require.ErrorContains(t, m.SetBackendOption("key", "value"), "machine is running")
}

func TestBackendOptionMount(t *testing.T) {
	m := CreateMachine(t)

	require.ErrorContains(t, m.SetBackendOption("mount", "nfs"), "unknown mount type")

	require.NoError(t, m.SetBackendOption("mount", "virtiofs"))
	options, err := m.BackendOptions()
	require.NoError(t, err)
	require.Equal(t, "virtiofs", options["mount"])

	/* An empty value selects the default */
	require.NoError(t, m.SetBackendOption("mount", ""))
	options, err = m.BackendOptions()
	require.NoError(t, err)
	require.Equal(t, "9p", options["mount"])
}

func TestImageLabelUniqueness(t *testing.T) {
	m := CreateMachine(t)

	_, err := m.CreateImageWithLabel("test.img", 1024*1024, "my-disk")
	require.NoError(t, err)

	_, err = m.CreateImageWithLabel("test2.img", 1024*1024, "my-disk")
	require.Error(t, err)
}

func TestImageExistingNotTruncated(t *testing.T) {
	m := CreateMachine(t)

	path := filepath.Join(t.TempDir(), "existing.img")

	// Populate image with data
	content := []byte("this data must be preserved")

	//nolint:gosec // The test intentionally uses normal umask-controlled file permissions.
	require.NoError(t, os.WriteFile(path, content, 0o666))

	// With size == -1 the image should already exist and its contents must not
	// be modified
	_, err := m.CreateImageWithLabel(path, -1, "existing")
	require.NoError(t, err)

	//nolint:gosec // path refers to a test-controlled temporary file.
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, got, "existing image contents must not be truncated")
}

func TestCommandEscaping(t *testing.T) {
	if InMachine() {
		t.Log("Running in the machine")
		require.Equal(t, "$s'n\\akes", testArg)
		t.Log(testArg)

		return
	}

	m := CreateMachine(t)
	exitcode, err := m.RunInMachineWithArgs([]string{
		"-test.v", "-test.run",
		"TestCommandEscaping", "-testarg", "$s'n\\akes",
	})
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

// linkedModulesDir returns a modules directory outside of the standard
// location, named after the release of the host's modules directory it
// links to.
func linkedModulesDir(t *testing.T, m *Machine) string {
	t.Helper()

	release, err := m.backend.KernelRelease()
	require.NoError(t, err)

	hostdir := filepath.Join("/lib/modules", release)
	if _, err := os.Stat(filepath.Join(hostdir, "modules.dep")); err != nil {
		t.Skipf("no kernel modules directory at %s: %v", hostdir, err)
	}

	moddir := filepath.Join(t.TempDir(), release)
	require.NoError(t, os.Symlink(hostdir, moddir))

	return moddir
}

func TestModulesPath(t *testing.T) {
	m := CreateMachine(t)
	moddir := linkedModulesDir(t, m)

	require.NoError(t, m.SetBackendOption("modules-path", moddir))

	exitcode, err := m.Run("test -e /lib/modules/$(uname -r)/modules.dep")
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

func TestModulesPathRelative(t *testing.T) {
	m := CreateMachine(t)
	moddir := linkedModulesDir(t, m)

	// Relative paths must be resolved to the real directory name, also
	// for ".", and to a symlink target independent of the working directory.
	t.Chdir(moddir)
	require.NoError(t, m.SetBackendOption("modules-path", "."))

	release, err := m.backend.KernelRelease()
	require.NoError(t, err)
	require.Equal(t, filepath.Base(moddir), release)

	exitcode, err := m.Run("test -e /lib/modules/$(uname -r)/modules.dep")
	require.NoError(t, err)
	require.Equal(t, 0, exitcode)
}

// readCpioFiles returns the content of the regular files in the cpio archive
// r, keyed by their path.
func readCpioFiles(t *testing.T, r io.Reader) map[string]string {
	t.Helper()

	files := make(map[string]string)
	reader := cpio.NewReader(r)
	for {
		hdr, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if hdr.IsTrailer() {
			break
		}
		if hdr.Type != cpio.TYPE_REG {
			continue
		}

		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		files[hdr.Name] = string(content)
	}

	return files
}

func TestModulesPathInitrd(t *testing.T) {
	m := CreateMachine(t)
	moddir := linkedModulesDir(t, m)

	require.NoError(t, m.SetBackendOption("modules-path", moddir))

	release, err := m.backend.KernelRelease()
	require.NoError(t, err)

	// modinfo is in /sbin, which is added to PATH when the machine starts.
	t.Setenv("PATH", os.Getenv("PATH")+":/sbin:/usr/sbin")

	for _, mergedUsr := range []bool{false, true} {
		t.Run(fmt.Sprintf("mergedUsr=%t", mergedUsr), func(t *testing.T) {
			m.mergedUsr = mergedUsr
			prefix := ""
			if mergedUsr {
				prefix = "/usr"
			}
			destdir := prefix + "/lib/modules/" + release

			var buf bytes.Buffer
			w := writerhelper.NewWriterHelper(&buf)
			require.NoError(t, m.writerKernelModules(w, moddir, m.backend.InitModules()))
			require.NoError(t, w.Close())

			// Everything is placed at the standard location within the
			// initrd, not at the location of the modules on the host.
			files := readCpioFiles(t, &buf)
			for name := range files {
				require.True(t, strings.HasPrefix(name, destdir+"/"), "%s is not within %s", name, destdir)
			}

			dep, ok := files[destdir+"/modules.dep"]
			require.True(t, ok, "modules.dep missing from the initrd")

			// Every module and dependency listed in modules.dep is in the
			// initrd, at the path modules.dep gives for it.
			for line := range strings.SplitSeq(dep, "\n") {
				if line == "" {
					continue
				}

				mod, deps, found := strings.Cut(line, ":")
				require.True(t, found, "malformed modules.dep line %q", line)
				for _, modpath := range append([]string{mod}, strings.Fields(deps)...) {
					require.True(t, strings.HasPrefix(modpath, "/lib/modules/"+release+"/"),
						"%s is not within the modules directory", modpath)
					require.Contains(t, files, prefix+modpath)
				}
			}
		})
	}
}

func TestKernelPathModulesDir(t *testing.T) {
	m := CreateMachine(t)

	// The kernel is installed as vmlinuz within the modules directory.
	moddir := filepath.Join(t.TempDir(), "1.2.3-test")
	require.NoError(t, os.Mkdir(moddir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(moddir, "modules.dep"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(moddir, "vmlinuz"), nil, 0o600))

	t.Chdir(moddir)
	require.NoError(t, m.SetBackendOption("kernel-path", "vmlinuz"))

	release, err := m.backend.KernelRelease()
	require.NoError(t, err)
	require.Equal(t, "1.2.3-test", release)
}
