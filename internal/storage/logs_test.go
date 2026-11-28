package storage

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/shutx-net/bellona/internal/domain"
)

const testAttempt domain.AttemptID = "attempt-0123456789abcdef"

const logRel = "attempts/attempt-0123456789abcdef/turns/0001/stdout.log"

func TestLogCreateMakesTheTurnDirectoryAndTheFile(t *testing.T) {
	s := newStore(t, Options{})
	f, err := s.CreateLog(domain.TurnLogPath(testAttempt, 1, domain.LogStdout), 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.Write([]byte("hello ")); n != 6 || err != nil {
		t.Fatalf("Write returned %d, %v", n, err)
	}
	if _, err := f.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(s.Dir(), filepath.FromSlash(logRel))
	if got := mustRead(t, p); string(got) != "hello world" {
		t.Errorf("the log holds %q", got)
	}
	wantMode(t, p, 0o600)
	wantMode(t, filepath.Dir(p), 0o700)
	if st := f.Stats(); st.Bytes != 11 || st.Dropped != 0 || st.Err != nil {
		t.Errorf("stats %+v", st)
	}

	// The other two logs go next to it.
	for _, name := range []domain.LogName{domain.LogStderr, domain.LogEvents} {
		g, err := s.CreateLog(domain.TurnLogPath(testAttempt, 1, name), 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"stdout.log", "stderr.log", "events.jsonl"} {
		if _, err := os.Stat(filepath.Join(filepath.Dir(p), name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLogCreateRefusesWhatIsNotATurnLog(t *testing.T) {
	s := newStore(t, Options{})
	for _, rel := range []string{
		"task.json",
		domain.AttemptOutputPath(testAttempt, 1),
		domain.TurnRecordPath(testAttempt, 1),
		domain.AttemptBindingPath(testAttempt),
		"attempts/attempt-0123456789abcdef/turns/0001/other.log",
		"attempts/attempt-0123456789abcdef/turns/0001/stdout.log/more",
		domain.EventsPath,
		domain.SnapshotPath,
		"logs/stdout.log",
	} {
		_, err := s.CreateLog(rel, 0)
		if !errors.Is(err, ErrNotLogPath) {
			t.Errorf("CreateLog(%q): %v, want ErrNotLogPath", rel, err)
		}
	}
	// An invalid Run path is refused as such.
	for _, rel := range []string{"", "/attempts/a/turns/0001/stdout.log", "attempts/../turns/0001/stdout.log"} {
		if _, err := s.CreateLog(rel, 0); !errors.Is(err, domain.ErrInvalidPath) {
			t.Errorf("CreateLog(%q): %v, want ErrInvalidPath", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), "attempts")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused CreateLog left a directory behind: %v", err)
	}
}

func TestLogCreateRefusesAnExistingFileAndSymbolicLinks(t *testing.T) {
	t.Run("an existing file", func(t *testing.T) {
		s := newStore(t, Options{})
		f, err := s.CreateLog(logRel, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("kept")); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = s.CreateLog(logRel, 0)
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("a second CreateLog: %v, want an error that matches fs.ErrExist", err)
		}
		if got := mustRead(t, filepath.Join(s.Dir(), filepath.FromSlash(logRel))); string(got) != "kept" {
			t.Errorf("the refused CreateLog changed the log to %q", got)
		}
	})

	t.Run("a symbolic link in place of the file", func(t *testing.T) {
		s := newStore(t, Options{})
		dir := filepath.Join(s.Dir(), filepath.FromSlash(filepath.Dir(logRel)))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "target")
		mustWrite(t, outside, []byte("outside"))
		for name, target := range map[string]string{"to a file": outside, "dangling": filepath.Join(t.TempDir(), "missing")} {
			link := filepath.Join(dir, "stdout.log")
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			_, err := s.CreateLog(logRel, 0)
			if !errors.Is(err, ErrSymlink) {
				t.Errorf("%s: CreateLog: %v, want ErrSymlink", name, err)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
		}
		if got := mustRead(t, outside); string(got) != "outside" {
			t.Errorf("the target of the link changed to %q", got)
		}
	})

	t.Run("a symbolic link in place of a directory", func(t *testing.T) {
		s := newStore(t, Options{})
		outside := t.TempDir()
		attempts := filepath.Join(s.Dir(), "attempts")
		if err := os.MkdirAll(attempts, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(attempts, string(testAttempt))); err != nil {
			t.Fatal(err)
		}
		_, err := s.CreateLog(logRel, 0)
		if !errors.Is(err, ErrSymlink) {
			t.Fatalf("CreateLog below a linked directory: %v, want ErrSymlink", err)
		}
		if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
			t.Errorf("the target of the link holds %v, %v", entries, err)
		}
	})

	t.Run("a file where a directory is needed", func(t *testing.T) {
		s := newStore(t, Options{})
		if err := os.MkdirAll(filepath.Join(s.Dir(), "attempts"), 0o700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(s.Dir(), "attempts", string(testAttempt)), []byte("x"))
		if _, err := s.CreateLog(logRel, 0); err == nil {
			t.Fatal("CreateLog below a regular file succeeded")
		}
	})
}

func TestLogCapCountsDroppedBytes(t *testing.T) {
	s := newStore(t, Options{})
	f, err := s.CreateLog(logRel, 10)
	if err != nil {
		t.Fatal(err)
	}
	writes := [][]byte{[]byte("0123"), []byte("456789ABC"), []byte("D"), nil, []byte("")}
	for _, w := range writes {
		if n, err := f.Write(w); n != len(w) || err != nil {
			t.Fatalf("Write(%q) returned %d, %v: a log never fails its caller", w, n, err)
		}
	}
	if st := f.Stats(); st.Bytes != 10 || st.Dropped != 4 || st.Err != nil {
		t.Errorf("stats %+v, want 10 bytes and 4 dropped", st)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, filepath.Join(s.Dir(), filepath.FromSlash(logRel))); string(got) != "0123456789" {
		t.Errorf("the log holds %q, want the first 10 bytes", got)
	}

	t.Run("a cap of zero or less is the default", func(t *testing.T) {
		g, err := s.CreateLog(domain.TurnLogPath(testAttempt, 1, domain.LogStderr), -1)
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close() //nolint:errcheck // the test asserts on what was written; a close error loses nothing
		if _, err := g.Write(bytes.Repeat([]byte("x"), 1<<16)); err != nil {
			t.Fatal(err)
		}
		if st := g.Stats(); st.Bytes != 1<<16 || st.Dropped != 0 {
			t.Errorf("stats %+v", st)
		}
	})
	if DefaultMaxLogSize != 64<<20 {
		t.Errorf("DefaultMaxLogSize is %d, want 64 MiB", DefaultMaxLogSize)
	}
}

func TestLogConcurrentWriters(t *testing.T) {
	s := newStore(t, Options{})
	const writers, perWriter, chunk = 8, 200, 7
	f, err := s.CreateLog(logRel, writers*perWriter*chunk-100)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			line := bytes.Repeat([]byte{byte('a' + w)}, chunk)
			for range perWriter {
				if n, err := f.Write(line); n != chunk || err != nil {
					t.Errorf("Write returned %d, %v", n, err)
					return
				}
				_ = f.Stats()
			}
		}()
	}
	wg.Wait()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	st := f.Stats()
	if st.Bytes+st.Dropped != writers*perWriter*chunk || st.Dropped != 100 {
		t.Errorf("stats %+v: bytes and dropped must add up to %d, with 100 dropped", st, writers*perWriter*chunk)
	}
	data := mustRead(t, filepath.Join(s.Dir(), filepath.FromSlash(logRel)))
	if int64(len(data)) != st.Bytes {
		t.Errorf("the file has %d bytes, the stats say %d", len(data), st.Bytes)
	}
	// A write is appended whole: the chunks of one writer never interleave.
	for i := 0; i+chunk <= len(data); i += chunk {
		if got := data[i : i+chunk]; !bytes.Equal(got, bytes.Repeat(got[:1], chunk)) {
			t.Fatalf("the chunk at %d is torn: %q", i, got)
		}
	}
}

func TestLogCloseIsIdempotentAndLateWritesAreDropped(t *testing.T) {
	s := newStore(t, Options{})
	f, err := s.CreateLog(logRel, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := f.Close(); err != nil {
			t.Fatalf("Close #%d: %v", i+1, err)
		}
	}
	if n, err := f.Write([]byte("late")); n != 4 || err != nil {
		t.Fatalf("a Write after Close returned %d, %v", n, err)
	}
	if st := f.Stats(); st.Bytes != 3 || st.Dropped != 4 || st.Err != nil {
		t.Errorf("stats %+v, want 3 bytes and 4 dropped", st)
	}
	if got := mustRead(t, filepath.Join(s.Dir(), filepath.FromSlash(logRel))); string(got) != "abc" {
		t.Errorf("the log holds %q", got)
	}
}

// A write error is remembered: the writer stops writing, counts the rest as
// dropped and reports the error through Stats and Close, never through Write.
func TestLogWriteErrorIsRemembered(t *testing.T) {
	s := newStore(t, Options{})
	f, err := s.CreateLog(logRel, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	// Close the descriptor behind the writer's back, so that the next write fails.
	f.mu.Lock()
	_ = f.f.Close()
	f.mu.Unlock()
	if n, err := f.Write([]byte("lost")); n != 4 || err != nil {
		t.Fatalf("Write returned %d, %v: a log never fails its caller", n, err)
	}
	if _, err := f.Write([]byte("more")); err != nil {
		t.Fatal(err)
	}
	st := f.Stats()
	if st.Err == nil || st.Bytes != 2 || st.Dropped != 8 {
		t.Errorf("stats %+v, want an error, 2 bytes and 8 dropped", st)
	}
	if err := f.Close(); err == nil || !errors.Is(err, st.Err) {
		t.Errorf("Close returned %v, want the first error %v", err, st.Err)
	}
	if err := f.Close(); err == nil {
		t.Error("a second Close lost the first error")
	}
}

func TestLogSurvivesTheStoreAndIsNeverAnArtifact(t *testing.T) {
	s := newStore(t, Options{})
	f, err := s.CreateLog(logRel, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The writer holds its own descriptor, so it outlives the Store.
	if _, err := f.Write([]byte("after the Store closed")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, filepath.Join(s.Dir(), filepath.FromSlash(logRel))); string(got) != "after the Store closed" {
		t.Errorf("the log holds %q", got)
	}
	// A closed Store creates no more logs.
	if _, err := s.CreateLog(domain.TurnLogPath(testAttempt, 1, domain.LogStderr), 0); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("CreateLog on a closed Store: %v", err)
	}

	// A log path stays reserved: no artifact is written or read there.
	s2 := reopen(t, s.Dir(), Options{})
	if _, err := s2.LoadJournal(); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.WriteArtifact(logRel, []byte("x")); !errors.Is(err, ErrReservedPath) {
		t.Errorf("WriteArtifact at a Turn log path: %v, want ErrReservedPath", err)
	}
	ref, err := domain.NewArtifactRef(logRel, []byte("after the Store closed"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.ReadArtifact(ref); !errors.Is(err, ErrReservedPath) {
		t.Errorf("ReadArtifact of a Turn log: %v, want ErrReservedPath", err)
	}
	if err := s2.VerifyArtifacts([]domain.ArtifactRef{ref}); !errors.Is(err, ErrReservedPath) {
		t.Errorf("VerifyArtifacts of a Turn log: %v, want ErrReservedPath", err)
	}
}
