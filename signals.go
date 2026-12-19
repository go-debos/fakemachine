//go:build linux && (arm64 || amd64)

// Signal handling while a machine runs.
//
// Without it, SIGTERM or SIGHUP stop fakemachine straight away: its deferred
// cleanup never runs, so the machine's temporary directory and any on-disk
// scratch file are left behind, and qemu keeps running, as nothing tells it
// that fakemachine has gone.
//
// Instead, Machine.startup catches SIGINT, SIGTERM and SIGHUP for the whole
// run:
//
//   - Before the machine starts, a caught signal is only recorded, and
//     startup returns rather than starting the machine.
//   - While the machine runs, the backend registers its process with forward
//     and each caught signal is sent on to it, so the machine stops and the
//     backend returns. A signal caught just before the process is registered
//     is sent on as soon as it is.
//   - Once startup has cleaned up after the machine, stop raises the caught
//     signal again, so fakemachine's caller is stopped by it as it would have
//     been, or sees it if it catches the signal itself.
//
// Signals which were ignored when fakemachine started, such as SIGHUP under
// nohup, are left ignored.

package fakemachine

import (
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
)

// The signals which would stop fakemachine before it cleans up after the
// machine.
var stopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// signalCatcher catches stopSignals while a machine runs and passes them on
// to the backend's process, so the machine stops and is cleaned up before
// fakemachine itself is stopped by the signal.
type signalCatcher struct {
	ch   chan os.Signal
	done chan struct{}

	mu      sync.Mutex
	caught  os.Signal
	process *os.Process
}

func catchSignals() *signalCatcher {
	c := &signalCatcher{ch: make(chan os.Signal, 1), done: make(chan struct{})}
	// Notify would stop a signal being ignored, for example SIGHUP under
	// nohup, so leave those alone
	for _, sig := range stopSignals {
		if !signal.Ignored(sig) {
			signal.Notify(c.ch, sig)
		}
	}
	go func() {
		defer close(c.done)
		for sig := range c.ch {
			c.mu.Lock()
			// Only the first signal is raised again, as it would have
			// stopped fakemachine before any later one
			if c.caught == nil {
				c.caught = sig
			}
			c.forwardLocked(sig)
			c.mu.Unlock()
		}
	}()

	return c
}

func (c *signalCatcher) forwardLocked(sig os.Signal) {
	if c.process != nil {
		_ = c.process.Signal(sig)
	}
}

// forward passes the caught signals on to p, the backend's process, until the
// returned function is called once p has been waited for. The process must
// exit on each of stopSignals. A signal caught before p was started is passed
// on straight away.
func (c *signalCatcher) forward(p *os.Process) func() {
	if c == nil {
		return func() {}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.process = p
	if c.caught != nil {
		c.forwardLocked(c.caught)
	}

	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.process = nil
	}
}

// Caught returns the first signal caught, or nil.
func (c *signalCatcher) Caught() os.Signal {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.caught
}

// stop stops catching signals. If one was caught, it is raised again now
// that the machine has been cleaned up, so that fakemachine's caller is
// stopped by it (or, if it catches it, sees it) as it would have been had
// fakemachine not caught it.
func (c *signalCatcher) stop() {
	signal.Stop(c.ch)
	close(c.ch)
	<-c.done
	if sig, ok := c.Caught().(syscall.Signal); ok {
		raise(sig)
	}
}

// raise sends sig to the calling thread rather than to the whole process, so
// it is handled before raise returns. Sent with kill(2), any thread could
// handle it later, and fakemachine's caller could exit first with a status
// of its own.
func raise(sig syscall.Signal) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	_ = syscall.Tgkill(os.Getpid(), syscall.Gettid(), sig)
}
