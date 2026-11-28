package claudestub

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// lockedLine is what the child writes to its standard output, a pipe to the
// stub, once it holds the lock and ignores the signals.
const lockedLine = "locked\n"

// runChild is the claude-stub-child program, the stand-in for a process that a
// host's tool starts and that outlives the host's graceful stops. It runs in
// mode hold-lock:
//
//	claude-stub-child hold-lock PATH [SECONDS]
//
// It opens PATH, takes an exclusive flock without waiting, ignores SIGINT and
// SIGTERM, writes "locked" to stdout and blocks for SECONDS (60 by default),
// its lifetime, before it returns 3. A SIGKILL, or the end of the lifetime,
// releases the lock, so a test that wants to know whether the child is gone
// asks for the lock.
func runChild(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "hold-lock" || len(args) > 3 {
		fmt.Fprintf(stderr, "%s: usage: hold-lock PATH [SECONDS]\n", ChildProgramName) //nolint:errcheck // the helper process reports through its exit code; its diagnostic is secondary
		return 2
	}
	lifetime := defaultLifetime
	if len(args) == 3 {
		n, err := strconv.Atoi(args[2])
		if err != nil || n <= 0 {
			fmt.Fprintf(stderr, "%s: invalid lifetime %q\n", ChildProgramName, args[2]) //nolint:errcheck // the helper process reports through its exit code; its diagnostic is secondary
			return 2
		}
		lifetime = time.Duration(n) * time.Second
	}
	f, err := os.OpenFile(args[1], os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", ChildProgramName, err) //nolint:errcheck // the helper process reports through its exit code; its diagnostic is secondary
		return 2
	}
	defer f.Close() //nolint:errcheck // the lock is released when the helper process ends; a close error changes nothing
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Fprintf(stderr, "%s: the lock is held elsewhere: %v\n", ChildProgramName, err) //nolint:errcheck // the helper process reports through its exit code; its diagnostic is secondary
		return 2
	}
	// The signals are ignored before the stub learns that the lock is held, so
	// that no stage of a stop can reach the child earlier.
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM)
	if _, err := io.WriteString(stdout, lockedLine); err != nil {
		return 2
	}
	timer := time.NewTimer(lifetime)
	defer timer.Stop()
	<-timer.C
	runtime.KeepAlive(f)
	return 3
}
