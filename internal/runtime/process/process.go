// Package process supervises one external command for an adapter (SPEC §11.2).
// It is host-neutral: it knows nothing about the command it runs, and it
// imports no other package of the module. It runs on Linux only.
//
// A Process runs the command as the leader of a new process group, with exactly
// the environment it is given, reads stdout and stderr concurrently into the
// caller's sinks, stops the command in stages on request, reaps the leader,
// kills what remains of the process group, and bounds the wait for pipes that
// a descendant outside the group holds open.
//
// # Process identity
//
// The supervisor never identifies a process by its PID alone. It signals only
// the leader that it started and has not reaped, and that leader's process
// group while the leader is unreaped. An unreaped leader, running or a zombie,
// keeps its PID, and so the group ID, from being reused: when the leader ends,
// the supervisor first observes the end without reaping (waitid with WNOWAIT),
// does everything that needs the group ID, and only then reaps the leader.
// The signals of a stop come from another goroutine, so they are sent under a
// lock that the reaping takes too, and none is sent once the leader has been
// reaped. Before it signals, the stop also asks the kernel, without reaping,
// whether the leader has ended (waitid with WNOHANG and WNOWAIT), because the
// goroutine that observes the end may not have run yet: a process that ended on
// its own before the stop began gets no signal and no stage. The cleanup kill is
// sent by the goroutine that does the reaping, before it reaps. Members of the group are found by their group membership in /proc,
// never by a remembered PID, and a descendant that left the group is not
// touched: the supervisor cannot know that a process that it did not start is
// the one it meant (SPEC §11.2).
package process

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Clock is the source of time for the grace periods and the stage times. Tests
// inject a fake one; the zero Spec uses the real clock.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// ErrInvalidSpec is matched by the error that Start returns for a Spec that
// cannot be run.
var ErrInvalidSpec = errors.New("process: invalid spec")

// Spec describes the command to run.
type Spec struct {
	// Path is the executable. A path that contains no slash is resolved with
	// exec.LookPath, which searches the PATH of the calling process, not Env. A
	// relative path with a slash is evaluated relative to Dir.
	Path string
	// Args are the arguments without argv[0]. argv[0] is Path.
	Args []string
	// Dir is the working directory; empty means the caller's.
	Dir string
	// Env is the complete environment of the command, as NAME=value entries. It
	// is never inherited: nil and empty both give the command an empty
	// environment.
	Env []string
	// Stdin is written to the command's standard input, which is then closed.
	// Nil gives the command an input that is closed at once.
	Stdin []byte
	// Stdout and Stderr receive the command's output, each from a goroutine of
	// the supervisor. A sink must be safe against being called from that
	// goroutine while the caller does something else, must not be the same
	// writer for both streams unless it is safe for concurrent use, and must not
	// block for good, because a blocked sink stalls the draining and so the
	// command. An error from a sink is ignored: the supervisor stops writing to
	// that sink and keeps draining. Nil discards.
	Stdout io.Writer
	Stderr io.Writer
	// Interrupt is the graceful signal that a stop sends to the leader first; 0
	// skips that stage, so the stop starts with SIGTERM to the group.
	Interrupt syscall.Signal
	// Grace is how long a stop waits after each of its first two stages, and how
	// long the supervisor waits for end of file on the pipes once the leader has
	// been reaped. It must be positive.
	Grace time.Duration
	// Clock times the grace periods; nil means the real clock.
	Clock Clock
}

func (s Spec) validate() error {
	switch {
	case s.Path == "":
		return fmt.Errorf("%w: no executable path", ErrInvalidSpec)
	case s.Grace <= 0:
		return fmt.Errorf("%w: the grace period must be positive, got %s", ErrInvalidSpec, s.Grace)
	case s.Interrupt < 0:
		return fmt.Errorf("%w: negative interrupt signal %d", ErrInvalidSpec, int(s.Interrupt))
	}
	return nil
}

// Action is one step of the staged stop.
type Action string

// The actions, in the order in which a stop takes them. Cleanup is not a stage
// of a stop: it is the kill of what remained of the process group after the
// leader ended.
const (
	// ActionInterrupt: Spec.Interrupt to the leader.
	ActionInterrupt Action = "interrupt"
	// ActionTerminate: SIGTERM to the process group.
	ActionTerminate Action = "terminate"
	// ActionKill: SIGKILL to the process group.
	ActionKill Action = "kill"
	// ActionCleanup: SIGKILL to the members of the process group that outlived
	// the leader.
	ActionCleanup Action = "cleanup"
)

// Stage records one signal that the supervisor sent and when.
type Stage struct {
	Action Action
	Signal syscall.Signal
	At     time.Time
}

// Exit is what the supervisor knows about the end of the command.
type Exit struct {
	// Code is the exit code, or -1 when a signal ended the leader.
	Code int
	// Signal is the signal that ended the leader, or 0 when it exited.
	Signal syscall.Signal
	// Stages are the signals that the supervisor sent, in the order sent.
	Stages []Stage
	// PipesHeldOpen reports that a descendant outside the process group kept
	// stdout or stderr open for the whole grace period after the leader ended,
	// so that the supervisor closed its read ends instead of reading to the end
	// of file. Output that the descendant wrote later is lost.
	PipesHeldOpen bool
}

// groupDeathBound bounds, in real time, how long the supervisor waits for the
// members of the process group that it killed to die. SIGKILL ends a process
// at once unless it sleeps uninterruptibly in the kernel; the bound keeps such
// a process from holding Wait.
const groupDeathBound = 5 * time.Second

// Process is a supervised command.
type Process struct {
	spec  Spec
	clock Clock
	cmd   *exec.Cmd
	pid   int

	stdin          *os.File // the write end of the command's standard input
	stdout, stderr *os.File // the read ends of its output
	copiers        sync.WaitGroup
	stdinDone      chan struct{}
	exited, done   chan struct{}
	stopOnce       sync.Once

	mu     sync.Mutex // guards the fields below, and orders every signal before the reaping
	stages []Stage
	reaped bool
	exit   Exit
}

// Start runs the command described by s. It returns an error and starts
// nothing when the Spec is invalid or the command cannot be started.
func Start(s Spec) (*Process, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	var pipes []*os.File
	closePipes := func() {
		for _, f := range pipes {
			f.Close() //nolint:errcheck // closing a pipe end on a failure path; the original error is returned and a close error changes nothing
		}
	}
	pipe := func() (r, w *os.File, err error) {
		r, w, err = os.Pipe()
		if err == nil {
			pipes = append(pipes, r, w)
		}
		return r, w, err
	}
	stdinR, stdinW, err := pipe()
	if err != nil {
		closePipes()
		return nil, fmt.Errorf("process: create the input pipe: %w", err)
	}
	stdoutR, stdoutW, err := pipe()
	if err != nil {
		closePipes()
		return nil, fmt.Errorf("process: create the output pipe: %w", err)
	}
	stderrR, stderrW, err := pipe()
	if err != nil {
		closePipes()
		return nil, fmt.Errorf("process: create the error pipe: %w", err)
	}

	cmd := exec.Command(s.Path, s.Args...) //nolint:gosec // running the caller's command is the purpose of the supervisor (SPEC section 11.2)
	cmd.Dir = s.Dir
	// A nil Env would inherit the caller's environment, so pass an empty one.
	cmd.Env = append([]string{}, s.Env...)
	// The command gets the pipe ends as files, so that exec starts no copying
	// goroutine and Wait returns when the leader has been reaped.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		closePipes()
		return nil, fmt.Errorf("process: start %s: %w", s.Path, err)
	}
	// The command has its own copies now.
	stdinR.Close()  //nolint:errcheck // the command holds its own copy of this pipe end; a close error changes nothing
	stdoutW.Close() //nolint:errcheck // the command holds its own copy of this pipe end; a close error changes nothing
	stderrW.Close() //nolint:errcheck // the command holds its own copy of this pipe end; a close error changes nothing

	p := &Process{
		spec:      s,
		clock:     s.Clock,
		cmd:       cmd,
		pid:       cmd.Process.Pid,
		stdin:     stdinW,
		stdout:    stdoutR,
		stderr:    stderrR,
		stdinDone: make(chan struct{}),
		exited:    make(chan struct{}),
		done:      make(chan struct{}),
	}
	if p.clock == nil {
		p.clock = realClock{}
	}
	go p.writeStdin(s.Stdin)
	p.copiers.Add(2)
	go p.drain(p.stdout, s.Stdout)
	go p.drain(p.stderr, s.Stderr)
	go p.supervise()
	return p, nil
}

// PID returns the process ID of the leader. It identifies the process only
// while the leader is unreaped, that is, until Done is closed.
func (p *Process) PID() int { return p.pid }

// Exited returns a channel that is closed once the leader has terminated. That
// is before the rest of its process group is killed and before the leader is
// reaped; Done closes when all of that and the draining are over.
func (p *Process) Exited() <-chan struct{} { return p.exited }

// Done returns a channel that is closed when Wait would return: the leader has
// been reaped, what remained of its group has been killed, and the output has
// been read to the end or given up on.
func (p *Process) Done() <-chan struct{} { return p.done }

// Wait blocks until Done is closed and returns how the command ended. It may be
// called many times and from several goroutines, and returns the same Exit.
func (p *Process) Wait() Exit {
	<-p.done
	e := p.exit
	e.Stages = slices.Clone(e.Stages)
	return e
}

// Stop starts the staged stop and returns at once; it never blocks, and only
// the first call has an effect. The stop sends Spec.Interrupt to the leader
// (unless it is 0) and records an interrupt stage. When the leader has not
// ended after Grace, it sends SIGTERM to the process group and records a
// terminate stage. After another Grace it sends SIGKILL to the group and
// records a kill stage. A stage is skipped, and the stop ends, as soon as the
// leader has ended, also when its end has not been noticed yet (send checks with
// waitid), so a process that ended on its own before the stop began gets no
// stage; whatever remains of the group is then killed by the supervisor itself.
// Use Wait or Done to learn that the command has ended.
//
// The stop is bounded, but not by twice the grace period alone. That is the bound
// of the stages: up to Grace after the interrupt and up to Grace after the
// termination. After the kill, the supervisor waits for the members of the
// process group to die for at most groupDeathBound of real time, and then for the
// output pipes for at most one more Grace, when a descendant that left the group
// holds them. Wait returns after all of that: in the worst case about three
// grace periods and groupDeathBound after Stop.
func (p *Process) Stop() {
	p.stopOnce.Do(func() {
		select {
		case <-p.exited:
		default:
			go p.runStop()
		}
	})
}

// runStop runs the stages of Stop. A stage is only taken while the leader has
// not ended; the Grace timer of a stage is registered after the stage was
// recorded, so a test that sees the timer knows the stage has been sent.
func (p *Process) runStop() {
	if p.spec.Interrupt != 0 {
		if p.send(ActionInterrupt, p.spec.Interrupt, false) || p.graceOrExit() {
			return
		}
	}
	if p.send(ActionTerminate, syscall.SIGTERM, true) || p.graceOrExit() {
		return
	}
	p.send(ActionKill, syscall.SIGKILL, true)
}

// graceOrExit waits for the leader to end or for Grace on the clock, and
// reports whether the leader ended.
func (p *Process) graceOrExit() bool {
	timer := p.clock.After(p.spec.Grace)
	select {
	case <-p.exited:
		return true
	case <-timer:
		return false
	}
}

// send signals the leader, or its process group, and records the stage when the
// signal was sent. It reports true when nothing was sent because the leader has
// ended, which stops the stages. A signal that fails for another reason is not
// recorded and the stages go on.
//
// A leader that has ended is a zombie until it is reaped, and a signal to a
// zombie succeeds. The check of p.exited is not enough for the tie rule (a
// process that ends on its own before any stop begins has no stop cause): the
// goroutine that closes p.exited may not have run yet, although the leader has
// already ended. So send asks the kernel, under the lock that the reaping takes
// too, with waitid(WNOHANG|WNOWAIT), which does not reap. The leader cannot be
// reaped while the lock is held, and one that ends after the check began its
// end after the stop did, so the stage is rightly recorded.
func (p *Process) send(a Action, sig syscall.Signal, group bool) (ended bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.exited:
		return true
	default:
	}
	if p.reaped || leaderEnded(p.pid) {
		return true
	}
	target := p.pid
	if group {
		target = -p.pid
	}
	if err := syscall.Kill(target, sig); err == nil {
		p.stages = append(p.stages, Stage{Action: a, Signal: sig, At: p.clock.Now()})
	}
	return false
}

// supervise follows the leader from its end to the last byte of output. The
// order matters: everything that needs the process group ID happens while the
// leader is still a zombie, and the reaping comes after it.
func (p *Process) supervise() {
	waitExit(p.pid)
	close(p.exited)

	p.killRemains()

	p.mu.Lock()
	// Reaps the leader, which has ended, so it returns at once. The error is an
	// ExitError for a non-zero status; what it says is read from ProcessState.
	_ = p.cmd.Wait()
	p.reaped = true
	p.mu.Unlock()

	code, sig := exitOf(p.cmd.ProcessState)
	held := p.awaitOutput()

	// The writer of the input may still be blocked on a command that never read
	// it. Closing its end ends that.
	p.stdin.Close() //nolint:errcheck // closing the end only ends a write that may be blocked; a close error changes nothing
	<-p.stdinDone

	p.mu.Lock()
	p.exit = Exit{Code: code, Signal: sig, Stages: slices.Clone(p.stages), PipesHeldOpen: held}
	p.mu.Unlock()
	close(p.done)
}

// killRemains kills the members of the leader's process group that outlived the
// leader, records a cleanup stage when there were any, and waits for them to
// die. The leader is a zombie here, so the group ID cannot belong to anyone
// else.
//
// A signal to the group always succeeds while the zombie leader is in it, so
// the success of the kill does not say that a process was reached. The members
// are counted in /proc first. When /proc cannot be read, the kill is recorded
// whenever it succeeded.
func (p *Process) killRemains() {
	live, known := groupMembers(p.pid)
	if err := syscall.Kill(-p.pid, syscall.SIGKILL); err != nil {
		return
	}
	if known && live == 0 {
		return
	}
	p.mu.Lock()
	p.stages = append(p.stages, Stage{Action: ActionCleanup, Signal: syscall.SIGKILL, At: p.clock.Now()})
	p.mu.Unlock()
	if !known {
		return
	}
	// A member that is killed ends a moment later, and it still holds what it
	// opened until then, such as a lock. Wait in real time, because the injected
	// clock does not run while the kernel ends the process.
	deadline := time.Now().Add(groupDeathBound)
	for delay := 100 * time.Microsecond; time.Now().Before(deadline); delay = min(2*delay, 5*time.Millisecond) {
		time.Sleep(delay)
		if n, ok := groupMembers(p.pid); !ok || n == 0 {
			return
		}
		syscall.Kill(-p.pid, syscall.SIGKILL) //nolint:errcheck // best effort: the group may be gone already (ESRCH)
	}
}

// awaitOutput waits for both copiers to reach end of file. When a descendant
// that left the process group still holds a pipe after Grace, it closes the
// read ends and reports true.
func (p *Process) awaitOutput() (held bool) {
	copied := make(chan struct{})
	go func() {
		p.copiers.Wait()
		close(copied)
	}()
	select {
	case <-copied:
	default:
		select {
		case <-copied:
		case <-p.clock.After(p.spec.Grace):
			// Closing a read end ends a Read that is blocked on it.
			p.stdout.Close() //nolint:errcheck // closing the read end only ends a blocked read; a close error changes nothing
			p.stderr.Close() //nolint:errcheck // closing the read end only ends a blocked read; a close error changes nothing
			held = true
			<-copied
		}
	}
	p.stdout.Close() //nolint:errcheck // the copiers have finished, so this only releases the read end (after Grace it is a second close); a close error changes nothing
	p.stderr.Close() //nolint:errcheck // the copiers have finished, so this only releases the read end (after Grace it is a second close); a close error changes nothing
	return held
}

// writeStdin delivers the input and closes the command's end of it. The write
// fails when the command has gone; that is not an error.
func (p *Process) writeStdin(data []byte) {
	defer close(p.stdinDone)
	if len(data) > 0 {
		p.stdin.Write(data) //nolint:errcheck // the command may exit without reading its input, and a write failure such as EPIPE is not a supervision error
	}
	p.stdin.Close() //nolint:errcheck // closing the end only ends a write that may be blocked; a close error changes nothing
}

// drain copies r to w until end of file or until r is closed. It keeps reading
// when the sink fails, so the command never blocks on a full pipe.
func (p *Process) drain(r *os.File, w io.Writer) {
	defer p.copiers.Done()
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 && w != nil {
			if wn, werr := w.Write(buf[:n]); werr != nil || wn < n {
				w = nil
			}
		}
		if err != nil {
			return
		}
	}
}

// exitOf reads how the leader ended from its wait status.
func exitOf(ps *os.ProcessState) (code int, sig syscall.Signal) {
	if ps == nil {
		return -1, 0
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -1, ws.Signal()
	}
	return ps.ExitCode(), 0
}

// pPID is P_PID of <sys/wait.h>: the ID given to waitid is a process ID.
const pPID = 1

// waitExit blocks until the process pid, a child of the caller, has terminated,
// and leaves it a zombie: waitid with WNOWAIT observes the end without reaping.
// A zombie keeps its PID, and with it the process group ID, from being reused.
// An error other than EINTR, such as ECHILD for a child that the runtime has
// already reaped, means there is nothing left to wait for.
func waitExit(pid int) {
	// siginfo_t is 128 bytes; the result is not read, but the kernel writes it.
	var info [16]uint64
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), syscall.WEXITED|syscall.WNOWAIT, 0, 0) //nolint:gosec // syscall has no waitid wrapper; the pointer is to a local buffer that the kernel fills during the call
		if errno != syscall.EINTR {
			return
		}
	}
}

// siginfoPIDOffset is the offset of si_pid in the siginfo_t that waitid fills in:
// a header of three ints, then the union of the signal data, which is aligned
// like a long.
const siginfoPIDOffset = (3*4 + int(unsafe.Sizeof(uintptr(0))) - 1) &^ (int(unsafe.Sizeof(uintptr(0))) - 1)

// leaderEnded reports whether the process pid, a child of the caller, has
// terminated, whether or not anyone has noticed: waitid with WNOHANG and WNOWAIT
// looks at the child without waiting and without reaping it, so a leader that is
// a zombie stays one, keeping its PID and its process group ID. A child that is
// not there any more (ECHILD) has ended too. When the question fails for another
// reason the leader counts as running, so that a stop is not silently dropped.
//
// The caller must hold Process.mu, so that the reaping cannot make the PID
// available again between this call and the signal that follows it.
func leaderEnded(pid int) bool {
	// siginfo_t is 128 bytes and is zeroed first: with WNOHANG the kernel leaves
	// si_pid at 0 when the child has not changed state.
	var info [16]uint64
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), syscall.WEXITED|syscall.WNOHANG|syscall.WNOWAIT, 0, 0) //nolint:gosec // syscall has no waitid wrapper; the pointer is to a local buffer that the kernel fills during the call
		switch errno {
		case 0:
			return *(*int32)(unsafe.Add(unsafe.Pointer(&info[0]), siginfoPIDOffset)) != 0 //nolint:gosec // reads si_pid from the local buffer that waitid filled; the offset lies within the 128 byte buffer
		case syscall.EINTR:
		case syscall.ECHILD:
			return true
		default:
			return false
		}
	}
}

// groupMembers counts the members of the process group pgid, other than its
// leader, that are not dead yet, by reading /proc. It reports false when /proc
// cannot be read.
//
// A member is identified by the group ID in its own stat file, never by a PID
// that the caller remembered. The caller holds the leader as an unreaped
// zombie, so the group ID cannot have been taken over by a new group.
func groupMembers(pgid int) (live int, known bool) {
	dir, err := os.Open("/proc")
	if err != nil {
		return 0, false
	}
	defer dir.Close() //nolint:errcheck // read-only /proc directory; a close error loses nothing
	names, err := dir.Readdirnames(-1)
	if err != nil && len(names) == 0 {
		return 0, false
	}
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil || pid == pgid {
			continue
		}
		if memberAlive(pid, pgid) {
			live++
		}
	}
	return live, true
}

// memberAlive reports whether the process pid belongs to the group pgid and has
// not finished dying. A process that vanishes while it is read counts as gone.
func memberAlive(pid, pgid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	state, group, ok := parseStat(string(stat))
	if !ok || group != pgid {
		return false
	}
	switch state {
	case "Z", "X", "x":
		// The main thread has ended, but its threads may still run and keep the
		// descriptors of the process, a lock among them, until the last of them
		// ends.
		return hasOtherThreads(pid)
	}
	return true
}

// parseStat reads the state and the process group ID from the content of a
// /proc/<pid>/stat file. The format is "pid (comm) state ppid pgrp ...". The
// command name may hold spaces and parentheses, so the fields start after the
// last parenthesis.
func parseStat(stat string) (state string, pgrp int, ok bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return "", 0, false
	}
	fields := strings.Fields(stat[i+1:])
	if len(fields) < 3 {
		return "", 0, false
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return "", 0, false
	}
	return fields[0], pgrp, true
}

// hasOtherThreads reports whether the process pid has a thread besides its main
// thread.
func hasOtherThreads(pid int) bool {
	dir, err := os.Open("/proc/" + strconv.Itoa(pid) + "/task")
	if err != nil {
		return false
	}
	defer dir.Close() //nolint:errcheck // read-only /proc directory; a close error loses nothing
	names, _ := dir.Readdirnames(-1)
	for _, name := range names {
		if name != strconv.Itoa(pid) {
			return true
		}
	}
	return false
}
