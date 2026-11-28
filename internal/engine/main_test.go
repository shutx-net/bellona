package engine

import (
	"os"
	"syscall"
	"testing"

	"github.com/shutx-net/bellona/internal/testutil/claudestub"
)

// TestMain makes the test binary serve as the stand-in for the Claude Code CLI
// (internal/testutil/claudestub). The end-to-end tests give the Claude Code
// adapter the symbolic link that claudestub.Install creates, and the adapter
// starts it as a child process: the call arrives here with the program name
// claude, runs the stub and ends. Every other call is an ordinary test run.
//
// The stub ends with syscall.Exit and not os.Exit: under -race, os.Exit(0)
// makes the race runtime wait for one second before the process ends, which a
// helper process has no use for. No test runs the real CLI; the one test that
// does is skipped unless BELLONA_REAL_CLAUDE is 1 (realclaude_test.go).
func TestMain(m *testing.M) {
	if code, ok := claudestub.Run(os.Args[0], os.Args[1:], os.Stdin, os.Stdout, os.Stderr); ok {
		syscall.Exit(code)
	}
	os.Exit(m.Run())
}
