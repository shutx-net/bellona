package claudestub

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
)

// releaseLine is what the barrier writes to a party that it lets go on.
const releaseLine = "go\n"

// Barrier is the test side of Scenario.Barrier: a listener on an abstract Unix
// socket (a name that starts with "@", which holds no file and no path of
// bounded length) to which every stub that reaches its barrier connects. Each
// writes its session ID and a newline, and waits for a line. The test sees
// every party arrive with Arrived and lets them go with Release, so that it
// proves that the processes ran at the same time without a delay. Abstract
// sockets belong to Linux, the platform of the project.
//
// A Barrier is safe for use from several goroutines. It never calls a method
// of the testing.TB from a goroutine of its own: what goes wrong reaches the
// test through Arrived.
type Barrier struct {
	name    string
	parties int
	ln      net.Listener
	wg      sync.WaitGroup // the accept loop and one reader for each connection

	mu       sync.Mutex
	changed  chan struct{} // closed, and replaced, whenever ids or err change
	conns    []net.Conn    // every connection that was accepted, for the cleanup
	waiting  []net.Conn    // the connections that have arrived and are not released
	ids      []string      // the session IDs, in arrival order
	released bool
	closed   bool
	err      error
}

// NewBarrier listens on a fresh abstract socket for parties stubs. The listener
// and every connection close at the end of the test; the cleanup waits for the
// goroutines of the barrier, so none outlives the test.
func NewBarrier(tb testing.TB, parties int) *Barrier {
	tb.Helper()
	if parties < 1 {
		tb.Fatalf("claudestub: a barrier needs at least one party, not %d", parties)
	}
	var random [8]byte
	rand.Read(random[:])
	name := "@claudestub-barrier-" + hex.EncodeToString(random[:])
	ln, err := net.Listen("unix", name)
	if err != nil {
		tb.Fatalf("claudestub: cannot listen on the barrier %s: %v", name, err)
	}
	b := &Barrier{name: name, parties: parties, ln: ln, changed: make(chan struct{})}
	b.wg.Add(1)
	go b.accept()
	tb.Cleanup(b.shutdown)
	return b
}

// Name returns the abstract socket name, to put in Scenario.Barrier.
func (b *Barrier) Name() string { return b.name }

// Arrived blocks until as many connections as the barrier has parties have each
// sent their line, and returns the session IDs of every connection that has, in
// the order in which the lines came in. It returns an error when ctx ends first
// or when a party broke the protocol; a stub that is held at the barrier stays
// held. It may be called again, and gives the same IDs or more.
func (b *Barrier) Arrived(ctx context.Context) ([]string, error) {
	for {
		b.mu.Lock()
		if len(b.ids) >= b.parties {
			ids := slices.Clone(b.ids)
			b.mu.Unlock()
			return ids, nil
		}
		if b.err != nil {
			err := b.err
			b.mu.Unlock()
			return nil, err
		}
		arrived, changed := len(b.ids), b.changed
		b.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, fmt.Errorf("claudestub: %d of %d parties arrived at the barrier %s: %w", arrived, b.parties, b.name, context.Cause(ctx))
		}
	}
}

// Release lets every party that has arrived go on, and every party that arrives
// later. It may be called again.
func (b *Barrier) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released = true
	for _, conn := range b.waiting {
		release(conn)
	}
	b.waiting = nil
}

// release writes the release line. A party that is gone needs none, so a
// failed write is dropped.
func release(conn net.Conn) { _, _ = io.WriteString(conn, releaseLine) }

// accept takes connections until the listener closes, and starts a reader for
// each.
func (b *Barrier) accept() {
	defer b.wg.Done()
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				b.fail(fmt.Errorf("claudestub: the barrier %s cannot accept a connection: %w", b.name, err))
			}
			return
		}
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			closeQuietly(conn)
			return
		}
		b.conns = append(b.conns, conn)
		b.wg.Add(1)
		b.mu.Unlock()
		go b.serve(conn)
	}
}

// serve reads the line of one party and records its arrival. A party that
// arrives after Release is let go at once.
func (b *Barrier) serve(conn net.Conn) {
	defer b.wg.Done()
	line, err := bufio.NewReader(conn).ReadString('\n')
	id := strings.TrimSuffix(line, "\n")
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case err != nil:
		// The cleanup closes the connections of the parties that are still held.
		if !b.closed {
			b.failLocked(fmt.Errorf("claudestub: a party of the barrier %s closed its connection before it sent its session ID: %w", b.name, err))
		}
		return
	case id == "":
		b.failLocked(fmt.Errorf("claudestub: a party of the barrier %s sent an empty session ID", b.name))
		return
	}
	b.ids = append(b.ids, id)
	if b.released {
		release(conn)
	} else {
		b.waiting = append(b.waiting, conn)
	}
	b.notifyLocked()
}

// fail records the first error that Arrived will report.
func (b *Barrier) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failLocked(err)
}

func (b *Barrier) failLocked(err error) {
	if b.err == nil {
		b.err = err
	}
	b.notifyLocked()
}

// notifyLocked wakes every call of Arrived that waits. The caller holds b.mu.
func (b *Barrier) notifyLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// shutdown ends the barrier: the listener and the connections close, and the
// goroutines end. A connection that the accept loop takes after this has set
// closed is closed by the loop itself.
func (b *Barrier) shutdown() {
	closeQuietly(b.ln)
	b.mu.Lock()
	b.closed = true
	conns := slices.Clone(b.conns)
	b.mu.Unlock()
	for _, conn := range conns {
		closeQuietly(conn)
	}
	b.wg.Wait()
}
