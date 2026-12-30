//go:build linux && (arm64 || amd64)

package fakemachine

import (
	"bytes"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	signalCleanupHelperEnv = "FAKEMACHINE_SIGNAL_CLEANUP_HELPER"
	signalIgnoredHelperEnv = "FAKEMACHINE_SIGNAL_IGNORED_HELPER"
)

func requireSignal(t *testing.T, ch <-chan os.Signal, want os.Signal) {
	t.Helper()
	select {
	case got := <-ch:
		require.Equal(t, want, got)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s was not delivered", want)
	}
}

func requireStoppedBy(t *testing.T, state *os.ProcessState, sig syscall.Signal, msgAndArgs ...any) {
	t.Helper()
	ws, ok := state.Sys().(syscall.WaitStatus)
	require.True(t, ok && ws.Signaled() && ws.Signal() == sig, msgAndArgs...)
}

// Processes other than this one whose command line mentions s.
func procsMentioning(s string) []string {
	var pids []string
	cmdlines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	self := strconv.Itoa(os.Getpid())
	for _, c := range cmdlines {
		pid := strings.Split(c, "/")[2]
		if pid == self {
			continue
		}
		//nolint:gosec // Only /proc cmdline files are read.
		if b, err := os.ReadFile(c); err == nil && strings.Contains(string(b), s) {
			pids = append(pids, pid)
		}
	}

	return pids
}

// A signal caught before the backend's process is registered is passed on to
// it straight away, and raised again when catching stops, so a caller which
// catches the signal itself sees it.
func TestSignalCatcher(t *testing.T) {
	if InMachine() {
		t.Skip("runs on the host")
	}

	// Stands in for a caller which catches the signal, and stops the
	// raised signal from ending the test
	caller := make(chan os.Signal, 2)
	signal.Notify(caller, syscall.SIGHUP)
	defer signal.Stop(caller)

	c := catchSignals()
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
	requireSignal(t, caller, syscall.SIGHUP)
	require.Eventually(t, func() bool {
		return c.Caught() == syscall.SIGHUP
	}, 5*time.Second, 10*time.Millisecond, "the signal was not caught")

	sleep, err := exec.LookPath("sleep")
	require.NoError(t, err)
	p, err := os.StartProcess(sleep, []string{"sleep", "60"}, &os.ProcAttr{})
	require.NoError(t, err)
	timeout := time.AfterFunc(10*time.Second, func() { _ = p.Kill() })
	defer timeout.Stop()

	stopForwarding := c.forward(p)
	state, err := p.Wait()
	stopForwarding()
	require.NoError(t, err)
	requireStoppedBy(t, state, syscall.SIGHUP, "the caught signal was not passed on: %v", state)

	c.stop()
	requireSignal(t, caller, syscall.SIGHUP)
}

// When more than one signal is caught, the first is raised again, as it is
// the one which would have stopped fakemachine.
func TestSignalCatcherFirst(t *testing.T) {
	if InMachine() {
		t.Skip("runs on the host")
	}

	caller := make(chan os.Signal, 3)
	signal.Notify(caller, syscall.SIGHUP, syscall.SIGTERM)
	defer signal.Stop(caller)

	c := catchSignals()
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM} {
		require.NoError(t, syscall.Kill(os.Getpid(), sig))
		requireSignal(t, caller, sig)
		require.Eventually(t, func() bool {
			return c.Caught() != nil
		}, 5*time.Second, 10*time.Millisecond, "the signal was not caught")
	}

	c.stop()
	requireSignal(t, caller, syscall.SIGHUP)
}

// Run by TestSignalCatcherIgnored with SIGHUP ignored.
func TestSignalCatcherIgnoredHelper(t *testing.T) {
	if os.Getenv(signalIgnoredHelperEnv) == "" || InMachine() {
		t.Skip("only runs as a helper of TestSignalCatcherIgnored")
	}

	c := catchSignals()
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))
	time.Sleep(200 * time.Millisecond)
	require.Nil(t, c.Caught(), "an ignored signal was caught")
	c.stop()
}

// A signal which is ignored, as SIGHUP is under nohup, stays ignored rather
// than being caught and raised again.
func TestSignalCatcherIgnored(t *testing.T) {
	if InMachine() || os.Getenv(signalIgnoredHelperEnv) != "" {
		t.Skip("runs on the host")
	}

	//nolint:noctx,gosec // Synchronous helper; it reruns this test binary with fixed arguments.
	cmd := exec.Command("/bin/sh", "-c",
		`trap "" HUP; exec "$0" -test.v -test.run '^TestSignalCatcherIgnoredHelper$'`, os.Args[0])
	cmd.Env = append(os.Environ(), signalIgnoredHelperEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "--- PASS: TestSignalCatcherIgnoredHelper")
}

// Run by TestSignalCleanup: runs a machine with an on-disk scratch file
// until it is stopped.
func TestSignalCleanupHelper(t *testing.T) {
	scratch := os.Getenv(signalCleanupHelperEnv)
	if scratch == "" || InMachine() {
		t.Skip("only runs as a helper of TestSignalCleanup")
	}

	m := CreateMachine(t)
	m.SetScratch(1024*1024*1024, scratch)
	_, err := m.Run("sleep 3600")
	t.Logf("machine returned: %v", err)
}

// Stopping fakemachine with a signal stops the machine and removes its
// temporary directory and scratch file, then stops fakemachine with the same
// signal. SIGKILL can't be caught, so the machine is stopped and the scratch
// file is gone, but the temporary directory is left with the result file.
func TestSignalCleanup(t *testing.T) {
	if InMachine() || os.Getenv(signalCleanupHelperEnv) != "" {
		t.Skip("runs on the host")
	}

	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			// The helper inherits an ignored signal, which fakemachine
			// then leaves alone, e.g. SIGINT for a background job
			if signal.Ignored(sig) {
				t.Skipf("%s is ignored", sig)
			}

			tmp := t.TempDir()
			scratch := t.TempDir()
			var out bytes.Buffer
			//nolint:noctx,gosec // Synchronous helper; it reruns this test binary with fixed arguments.
			cmd := exec.Command(os.Args[0], "-test.v", "-test.run", "^TestSignalCleanupHelper$",
				"-backend", backendName)
			cmd.Env = append(os.Environ(), signalCleanupHelperEnv+"="+scratch, "TMPDIR="+tmp)
			cmd.Stdout = &out
			cmd.Stderr = &out
			// A machine process which outlives fakemachine keeps the output
			// open; don't wait for it
			cmd.WaitDelay = 5 * time.Second
			require.NoError(t, cmd.Start())
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				for _, p := range procsMentioning(tmp) {
					if pid, err := strconv.Atoi(p); err == nil {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				}
			})

			// The machine's processes refer to its temporary directory,
			// for example qemu to the initrd in it
			require.Eventually(t, func() bool {
				return len(procsMentioning(tmp)) > 0
			}, 60*time.Second, 100*time.Millisecond, "machine did not start:\n%s", &out)

			require.NoError(t, cmd.Process.Signal(sig))
			// Fail rather than hang if the signal doesn't stop the helper
			timeout := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
			defer timeout.Stop()
			_ = cmd.Wait()

			requireStoppedBy(t, cmd.ProcessState, sig,
				"fakemachine was not stopped by %s: %v\n%s", sig, cmd.ProcessState, &out)
			require.Eventually(t, func() bool {
				return len(procsMentioning(tmp)) == 0
			}, 10*time.Second, 100*time.Millisecond, "machine processes survived %s", sig)
			if sig == syscall.SIGKILL {
				left, err := filepath.Glob(filepath.Join(tmp, "*", "*"))
				require.NoError(t, err)
				require.Len(t, left, 1, "more than the result file survived %s: %v", sig, left)
				require.Equal(t, "result", filepath.Base(left[0]))
			} else {
				left, err := filepath.Glob(filepath.Join(tmp, "*"))
				require.NoError(t, err)
				require.Empty(t, left, "temporary directory survived %s", sig)
			}
			left, err := filepath.Glob(filepath.Join(scratch, "*"))
			require.NoError(t, err)
			require.Empty(t, left, "scratch file survived %s", sig)
		})
	}
}
