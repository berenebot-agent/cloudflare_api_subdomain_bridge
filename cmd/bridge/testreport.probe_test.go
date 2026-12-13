//go:build crashprobe

package main

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// Crash probes, compiled only with -tags crashprobe. The normal suite never
// sees them (they would show up as skips). scripts/test-runner-harness.sh is
// the only caller that builds with the tag; they exist to produce genuine
// mid-test deaths for the crash-attribution tests.
//
//	BRIDGE_TEST_CRASH=goroutine   a goroutine dies during TestCrashGoroutine
//	BRIDGE_TEST_CRASH=os          the process is SIGKILLed during TestCrashOS

// TestCrashGoroutine dies inside a goroutine while the test is running. The
// test's own bracket is open, so the runner must report ERROR, not PASS.
func TestCrashGoroutine(t *testing.T) {
	if os.Getenv("BRIDGE_TEST_CRASH") != "goroutine" {
		t.Skip("crash probe: set BRIDGE_TEST_CRASH=os")
	}
	b := begin(t)
	defer b.end()
	b.note("about to die in a goroutine from inside %s", t.Name())
	done := make(chan struct{})
	go func() {
		emitProbeDeath("goroutine", "probe goroutine died")
		var p *int
		_ = *p // panics on a nil dereference: the engine prints a frame here
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// TestCrashOS is SIGKILLed mid-test: no TEST record, no stack trace. The
// runner must report ERROR against this bracket and its file, never PASS.
func TestCrashOS(t *testing.T) {
	if os.Getenv("BRIDGE_TEST_CRASH") != "os" {
		t.Skip("crash probe: set BRIDGE_TEST_CRASH=os")
	}
	b := begin(t)
	defer b.end()
	b.note("about to SIGKILL this process from inside %s", t.Name())
	emitProbeDeath("process", "probe killed the process")
	time.Sleep(50 * time.Millisecond)
	_ = syscall.Kill(syscall.Getpid(), syscall.SIGKILL)
	select {} // unreachable in practice; keeps the compiler honest
}
