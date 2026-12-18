//go:build linux && (arm64 || amd64)

package fakemachine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGuestKernelPanic(t *testing.T) {
	cases := []struct {
		name    string
		console string
		want    string
	}{
		{
			name:    "no panic",
			console: "[    0.000000] Linux version 6.12\r\nWelcome to Debian\r\n",
			want:    "",
		},
		{
			name: "panic with timestamp",
			console: "[    0.000000] Linux version 6.12\r\n" +
				"[    1.234567] Kernel panic - not syncing: sysrq triggered crash\r\n" +
				"[    1.234568] CPU: 0 PID: 1 Comm: sh\r\n",
			want: "Kernel panic - not syncing: sysrq triggered crash",
		},
		{
			name:    "panic without timestamp or trailing newline",
			console: "Kernel panic - not syncing: Attempted to kill init!",
			want:    "Kernel panic - not syncing: Attempted to kill init!",
		},
		{
			name: "panic after a line longer than 1 MiB",
			console: strings.Repeat("x", 2*1024*1024) + "\r\n" +
				"[    1.234567] Kernel panic - not syncing: Out of memory\r\n",
			want: "Kernel panic - not syncing: Out of memory",
		},
		{
			name: "panic split across two chunks of a long line",
			console: strings.Repeat("x", consoleLogChunkSize-5) +
				"Kernel panic - not syncing: split\r\n",
			want: "Kernel panic - not syncing: split",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "console.log")
			//nolint:gosec // The test uses normal umask-controlled permissions.
			require.NoError(t, os.WriteFile(log, []byte(c.console), 0o644))

			msg, err := guestKernelPanic(log)
			require.NoError(t, err)
			require.Equal(t, c.want, msg)
		})
	}
}

func TestGuestKernelPanicMissingLog(t *testing.T) {
	msg, err := guestKernelPanic(filepath.Join(t.TempDir(), "missing.log"))
	require.NoError(t, err)
	require.Empty(t, msg)
}

func TestKernelPanic(t *testing.T) {
	m := CreateMachine(t)
	switch m.backend.Name() {
	case "qemu", "kvm":
	default:
		t.Skipf("panic detection is not supported by the %s backend", m.backend.Name())
	}

	// Writing c to sysrq-trigger crashes the kernel
	_, err := m.Run("echo c > /proc/sysrq-trigger")
	require.Error(t, err)
	require.ErrorContains(t, err, "guest kernel panic")
}

func TestGuestInitFailure(t *testing.T) {
	cases := []struct {
		name    string
		console string
		want    string
	}{
		{
			name:    "no failure",
			console: "[    0.000000] Linux version 6.12\r\nWelcome to Debian\r\n",
			want:    "",
		},
		{
			name: "failure",
			console: "[    0.000000] Linux version 6.12\r\n" +
				"fakemachine: failed to mount /usr, the kernel may lack required drivers\r\n" +
				"[    1.234567] reboot: Power down\r\n",
			want: "fakemachine: failed to mount /usr, the kernel may lack required drivers",
		},
		{
			name:    "failure without trailing newline",
			console: "fakemachine: failed to mount /usr",
			want:    "fakemachine: failed to mount /usr",
		},
		{
			name: "marker not at the start of a line",
			console: "[    1.234567] fakemachine: not from the initscript\r\n" +
				"[    1.234568] systemd[1]: fakemachine.service: Failed\r\n",
			want: "",
		},
		{
			name: "marker in a later chunk of a long line",
			console: strings.Repeat("x", consoleLogChunkSize) +
				"fakemachine: not at the start of the line\r\n",
			want: "",
		},
		{
			name: "failure after a line longer than a chunk",
			console: strings.Repeat("x", 2*consoleLogChunkSize) + "\r\n" +
				"fakemachine: failed to mount /usr\r\n",
			want: "fakemachine: failed to mount /usr",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "console.log")
			//nolint:gosec // The test uses normal umask-controlled permissions.
			require.NoError(t, os.WriteFile(log, []byte(c.console), 0o644))

			msg, err := guestInitFailure(log)
			require.NoError(t, err)
			require.Equal(t, c.want, msg)
		})
	}
}

func TestGuestInitFailureMissingLog(t *testing.T) {
	msg, err := guestInitFailure(filepath.Join(t.TempDir(), "missing.log"))
	require.NoError(t, err)
	require.Empty(t, msg)
}
