package storage

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// The lock-free access of other processes to a Run (SPEC §15, §15.1): the
// cancellation request that bellona cancel writes while the engine that runs the Run
// holds the lock, and the readers that status, inspect and logs use.

var requestTime = time.Date(2026, 11, 29, 12, 30, 0, 123456789, time.FixedZone("JST", 9*3600))

func TestCancelRequestIsAContract(t *testing.T) {
	if err := strictjson.CheckContractType(reflect.TypeFor[CancelRequest]()); err != nil {
		t.Errorf("CheckContractType(CancelRequest) = %v", err)
	}
	good := CancelRequest{SchemaVersion: CancelRequestSchemaVersion, RequestedAt: baseTime}
	if err := good.Validate(); err != nil {
		t.Errorf("a valid request is refused: %v", err)
	}
	for name, bad := range map[string]CancelRequest{
		"another schema version": {SchemaVersion: 2, RequestedAt: baseTime},
		"no time":                {SchemaVersion: CancelRequestSchemaVersion},
		"a time outside UTC":     {SchemaVersion: CancelRequestSchemaVersion, RequestedAt: requestTime},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

// RequestCancel writes cancel-request.json while another Store holds the Run lock,
// takes no lock itself, and leaves no temporary file behind.
func TestRequestCancelWritesWhileAnotherStoreHoldsTheLock(t *testing.T) {
	s := newStore(t, Options{})
	appendAll(t, s, 2)
	if requested, err := s.CancelRequested(); err != nil || requested {
		t.Fatalf("CancelRequested before the request = %v, %v", requested, err)
	}
	if _, err := OpenRun(s.Dir(), Options{}); !errors.Is(err, ErrLocked) {
		t.Fatalf("the Run is not locked: %v", err)
	}
	if err := RequestCancel(s.Dir(), requestTime); err != nil {
		t.Fatalf("RequestCancel: %v", err)
	}

	p := filepath.Join(s.Dir(), domain.CancelRequestPath)
	wantMode(t, p, 0o600)
	req, err := strictjson.Decode[CancelRequest](mustRead(t, p))
	if err != nil {
		t.Fatalf("the request does not decode: %v", err)
	}
	if req.SchemaVersion != CancelRequestSchemaVersion || !req.RequestedAt.Equal(requestTime) || req.RequestedAt.Location() != time.UTC {
		t.Errorf("the request is %+v, want schema version 1 and %s in UTC", req, requestTime.UTC())
	}
	if requested, err := s.CancelRequested(); err != nil || !requested {
		t.Errorf("CancelRequested after the request = %v, %v", requested, err)
	}
	assertNoTempFiles(t, s.Dir())
	// The holder goes on as if nothing had happened, and the file is no artifact.
	if err := s.AppendEvent(testRecord(t, 3)); err != nil {
		t.Errorf("the holder cannot append after the request: %v", err)
	}
	if _, err := s.WriteArtifact(domain.CancelRequestPath, []byte("x")); !errors.Is(err, ErrReservedPath) {
		t.Errorf("WriteArtifact of the request path = %v, want ErrReservedPath", err)
	}
}

// RequestCancel does not create the lock file: it takes no lock, so a Run directory
// that was never locked stays without one.
func TestRequestCancelTakesNoLock(t *testing.T) {
	dir := newRunDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, domain.EventsPath), nil)
	if err := RequestCancel(dir, baseTime); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, domain.LockPath)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("RequestCancel created %s: %v", domain.LockPath, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, domain.CancelRequestPath)); err != nil {
		t.Errorf("no request file: %v", err)
	}
}

// An existing request is left as it is: asking again changes neither the content nor
// the modification time, and creates no file.
func TestRequestCancelIsIdempotent(t *testing.T) {
	s := newStore(t, Options{})
	if err := RequestCancel(s.Dir(), baseTime); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(s.Dir(), domain.CancelRequestPath)
	before, fiBefore, files := mustRead(t, p), mustStat(t, p), fileSet(t, s.Dir())
	if err := RequestCancel(s.Dir(), baseTime.Add(time.Hour)); err != nil {
		t.Fatalf("the second request: %v", err)
	}
	if after := mustRead(t, p); !bytes.Equal(after, before) {
		t.Errorf("the second request changed the file:\n%s\nwas:\n%s", after, before)
	}
	if fiAfter := mustStat(t, p); !fiAfter.ModTime().Equal(fiBefore.ModTime()) {
		t.Errorf("the modification time moved from %s to %s", fiBefore.ModTime(), fiAfter.ModTime())
	}
	if after := fileSet(t, s.Dir()); !reflect.DeepEqual(after, files) {
		t.Errorf("the second request changed the file set: %v, was %v", after, files)
	}
}

// Whatever is named cancel-request.json counts as a request and is never replaced or
// followed: the existence of the name is the signal.
func TestCancelRequestedCountsAnyEntry(t *testing.T) {
	s := newStore(t, Options{})
	target := filepath.Join(t.TempDir(), "elsewhere")
	mustWrite(t, target, []byte("not a request"))
	p := filepath.Join(s.Dir(), domain.CancelRequestPath)
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
	if requested, err := s.CancelRequested(); err != nil || !requested {
		t.Errorf("CancelRequested with a symbolic link there = %v, %v", requested, err)
	}
	if err := RequestCancel(s.Dir(), baseTime); err != nil {
		t.Fatalf("RequestCancel: %v", err)
	}
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("the entry was replaced: %v, %v", fi, err)
	}
	if got := mustRead(t, target); string(got) != "not a request" {
		t.Errorf("the target of the link was written: %q", got)
	}
}

func TestCancelRequestedOnAStoreThatIsClosed(t *testing.T) {
	s := newStore(t, Options{})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CancelRequested(); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("CancelRequested on a closed Store = %v, want ErrStoreClosed", err)
	}
}

// RequestCancel refuses a Run directory that does not exist, one that is a symbolic
// link (the request would land elsewhere), one that is no Run (no journal) and a name
// that is no Run ID, and writes nothing in any of these cases.
func TestRequestCancelRefusals(t *testing.T) {
	t.Run("a Run directory that does not exist", func(t *testing.T) {
		dir := newRunDir(t)
		if err := RequestCancel(dir, baseTime); !errors.Is(err, ErrRunNotFound) {
			t.Errorf("RequestCancel = %v, want ErrRunNotFound", err)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("RequestCancel created %s: %v", dir, err)
		}
	})
	t.Run("a symbolic link", func(t *testing.T) {
		s := newStore(t, Options{})
		before := fileSet(t, s.Dir())
		link := RunDir(t.TempDir(), "run-fedcba9876543210")
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(s.Dir(), link); err != nil {
			t.Fatal(err)
		}
		if err := RequestCancel(link, baseTime); !errors.Is(err, ErrSymlink) {
			t.Errorf("RequestCancel = %v, want ErrSymlink", err)
		}
		if after := fileSet(t, s.Dir()); !reflect.DeepEqual(after, before) {
			t.Errorf("the request reached the target of the link: %v, was %v", after, before)
		}
	})
	t.Run("a file", func(t *testing.T) {
		dir := newRunDir(t)
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, dir, []byte("x"))
		if err := RequestCancel(dir, baseTime); !errors.Is(err, ErrRunNotFound) {
			t.Errorf("RequestCancel = %v, want ErrRunNotFound", err)
		}
	})
	t.Run("a directory without a journal", func(t *testing.T) {
		dir := newRunDir(t)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		var pe *PathError
		err := RequestCancel(dir, baseTime)
		if !errors.As(err, &pe) || pe.Path != domain.EventsPath || !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("RequestCancel = %v, want a path error for %s that matches fs.ErrNotExist", err, domain.EventsPath)
		}
		if got := fileSet(t, dir); len(got) != 1 {
			t.Errorf("RequestCancel wrote into a directory that is no Run: %v", got)
		}
	})
	t.Run("a name that is no Run ID", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "runs", "not-a-run")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(dir, domain.EventsPath), nil)
		if err := RequestCancel(dir, baseTime); err == nil {
			t.Error("RequestCancel accepted a directory whose name is no Run ID")
		}
		if _, err := os.Lstat(filepath.Join(dir, domain.CancelRequestPath)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a request was written: %v", err)
		}
	})
	t.Run("no time", func(t *testing.T) {
		s := newStore(t, Options{})
		if err := RequestCancel(s.Dir(), time.Time{}); err == nil {
			t.Error("RequestCancel accepted a request without a time")
		}
		if requested, _ := s.CancelRequested(); requested {
			t.Error("a request was written")
		}
	})
}

func mustStat(t *testing.T, p string) fs.FileInfo {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// ---------------------------------------------------------------------------
// ReadJournal
// ---------------------------------------------------------------------------

// ReadJournal returns the complete records of a journal that another Store holds,
// and the same records that LoadJournal decodes.
func TestReadJournalReadsWhileTheLockIsHeld(t *testing.T) {
	s := newStore(t, Options{})
	appendAll(t, s, 4)
	records, err := ReadJournal(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 4 {
		t.Fatalf("%d records, want 4", len(records))
	}
	for i, r := range records {
		if want := testRecord(t, uint64(i+1)); !bytes.Equal(r, want) {
			t.Errorf("record %d is %q, want %q", i+1, r, want)
		}
	}
	// The result is the reader's own: changing it changes nothing in the file.
	records[0][0] = 'X'
	again, err := ReadJournal(s.Dir())
	if err != nil || again[0][0] == 'X' {
		t.Errorf("a second read returned %v, %v", again, err)
	}
	// An empty journal has no records.
	empty := newStore(t, Options{})
	if records, err := ReadJournal(empty.Dir()); err != nil || len(records) != 0 {
		t.Errorf("ReadJournal of an empty journal = %v, %v", records, err)
	}
}

// An incomplete trailing record is ignored and left in place: ReadJournal recovers
// nothing, so the file is byte for byte as it was and logs/ is not created.
func TestReadJournalIgnoresTheIncompleteTailAndLeavesItInPlace(t *testing.T) {
	r1, r2, r3 := testRecord(t, 1), testRecord(t, 2), testRecord(t, 3)
	complete := journalBytes(r1, r2)
	for _, tail := range []struct {
		name string
		data []byte
	}{
		{"half a record", r3[:len(r3)/2]},
		{"a whole record without its newline", r3},
		{"garbage without a newline", []byte("not json at all")},
		{"NULs without a newline", []byte("\x00\x00\x00\x00")},
		{"NULs then a newline", []byte("\x00\x00\x00\n")},
		{"NULs, a newline, more NULs", []byte("\x00\x00\n\x00\x00\x00")},
		{"NULs then a partial record", []byte("\x00\x00\x00" + string(r3[:5]))},
	} {
		t.Run(tail.name, func(t *testing.T) {
			raw := append(bytes.Clone(complete), tail.data...)
			_, dir := journalWith(t, raw) // the Store of journalWith holds the lock
			records, err := ReadJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 2 || !bytes.Equal(records[0], r1) || !bytes.Equal(records[1], r2) {
				t.Errorf("records = %q, want the first two", records)
			}
			requireJournalUntouched(t, dir, raw)
		})
	}
	t.Run("only a tail", func(t *testing.T) {
		raw := []byte("{\"schemaVersion\":1,\"se")
		_, dir := journalWith(t, raw)
		if records, err := ReadJournal(dir); err != nil || len(records) != 0 {
			t.Errorf("ReadJournal = %q, %v", records, err)
		}
		requireJournalUntouched(t, dir, raw)
	})
}

// A record that ends with a newline is complete, whatever it holds: ReadJournal does
// not decode, so a garbage line in the middle is returned for the caller to judge. A
// record that is longer than domain.MaxEventSize is corruption.
func TestReadJournalReportsOversizeRecordsAsCorruption(t *testing.T) {
	r1, r2 := testRecord(t, 1), testRecord(t, 2)
	over := bytes.Repeat([]byte("x"), domain.MaxEventSize+1)
	nuls := bytes.Repeat([]byte{0}, domain.MaxEventSize+1)
	tests := []struct {
		name string
		raw  []byte
		line int
	}{
		{"oversize record in the middle", journalBytes(r1, over, r2), 2},
		{"oversize record at the end, newline-terminated", journalBytes(r1, over), 2},
		{"oversize first record", journalBytes(over, r1), 1},
		{"oversize NUL record in the middle", journalBytes(r1, nuls, r2), 2},
		{"much more than the limit without a newline", append(journalBytes(r1), bytes.Repeat([]byte("x"), 5*domain.MaxEventSize+3)...), 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, dir := journalWith(t, tt.raw)
			records, err := ReadJournal(dir)
			var je *JournalError
			if !errors.Is(err, ErrJournalCorrupt) || !errors.As(err, &je) {
				t.Fatalf("ReadJournal = %v, want a *JournalError that matches ErrJournalCorrupt", err)
			}
			if je.Line != tt.line || records != nil {
				t.Errorf("the error is for line %d (want %d), records = %d", je.Line, tt.line, len(records))
			}
			requireJournalUntouched(t, dir, tt.raw)
		})
	}
	t.Run("a garbage line is a record", func(t *testing.T) {
		raw := journalBytes(r1, []byte("garbage"), r2)
		_, dir := journalWith(t, raw)
		records, err := ReadJournal(dir)
		if err != nil || len(records) != 3 || string(records[1]) != "garbage" {
			t.Errorf("ReadJournal = %q, %v", records, err)
		}
	})
	t.Run("a record of the largest size is a record", func(t *testing.T) {
		exact := bytes.Repeat([]byte("x"), domain.MaxEventSize)
		_, dir := journalWith(t, journalBytes(r1, exact))
		records, err := ReadJournal(dir)
		if err != nil || len(records) != 2 || len(records[1]) != domain.MaxEventSize {
			t.Errorf("ReadJournal = %d records, %v", len(records), err)
		}
	})
}

func TestReadJournalRefusals(t *testing.T) {
	if _, err := ReadJournal(newRunDir(t)); !errors.Is(err, ErrRunNotFound) {
		t.Errorf("a missing Run directory: %v, want ErrRunNotFound", err)
	}
	dir := newRunDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var pe *PathError
	if _, err := ReadJournal(dir); !errors.As(err, &pe) || pe.Path != domain.EventsPath || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a Run directory without a journal: %v", err)
	}
	if got := fileSet(t, dir); len(got) != 1 {
		t.Errorf("the refusal created %v", got)
	}
	// A journal that is a symbolic link is not read.
	other := filepath.Join(t.TempDir(), "elsewhere")
	mustWrite(t, other, journalBytes(testRecord(t, 1)))
	if err := os.Symlink(other, filepath.Join(dir, domain.EventsPath)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJournal(dir); !errors.Is(err, ErrSymlink) {
		t.Errorf("a journal that is a symbolic link: %v, want ErrSymlink", err)
	}
	// So is a Run directory that is one.
	s := newStore(t, Options{})
	link := RunDir(t.TempDir(), "run-fedcba9876543210")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(s.Dir(), link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJournal(link); !errors.Is(err, ErrSymlink) {
		t.Errorf("a Run directory that is a symbolic link: %v, want ErrSymlink", err)
	}
}

// ---------------------------------------------------------------------------
// ReadArtifactAt
// ---------------------------------------------------------------------------

func TestReadArtifactAtVerifiesLikeReadArtifact(t *testing.T) {
	s := newStore(t, Options{})
	data := []byte("{\"verdict\":\"accepted\"}\n")
	ref, err := s.WriteArtifact("plans/rev-0001/plan.json", data)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadArtifactAt(s.Dir(), ref) // while s holds the lock
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("ReadArtifactAt = %q, %v", got, err)
	}
	p := filepath.Join(s.Dir(), filepath.FromSlash(ref.Path))

	// The same size and another hash.
	mustWrite(t, p, bytes.Repeat([]byte("y"), len(data)))
	if _, err := ReadArtifactAt(s.Dir(), ref); !errors.Is(err, ErrArtifactMismatch) {
		t.Errorf("a changed file: %v, want ErrArtifactMismatch", err)
	}
	// Another size.
	mustWrite(t, p, append(bytes.Clone(data), 'x'))
	if _, err := ReadArtifactAt(s.Dir(), ref); !errors.Is(err, ErrArtifactMismatch) {
		t.Errorf("a longer file: %v, want ErrArtifactMismatch", err)
	}
	// The verdict of the Store agrees on every case.
	if _, err := s.ReadArtifact(ref); !errors.Is(err, ErrArtifactMismatch) {
		t.Errorf("ReadArtifact of the longer file: %v", err)
	}

	// A missing file.
	gone := mustRef(t, "plans/rev-0002/plan.json", data)
	if _, err := ReadArtifactAt(s.Dir(), gone); !errors.Is(err, ErrArtifactMissing) || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing artifact: %v, want ErrArtifactMissing", err)
	}
	// A reserved path is no artifact.
	if _, err := ReadArtifactAt(s.Dir(), mustRef(t, domain.EventsPath, []byte("x"))); !errors.Is(err, ErrReservedPath) {
		t.Errorf("the journal as an artifact: %v, want ErrReservedPath", err)
	}
	// A symbolic link at a component of the path is refused, even inside the Run directory.
	other := filepath.Join(s.Dir(), "real")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(other, "plan.json"), data)
	if err := os.Symlink(other, filepath.Join(s.Dir(), "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadArtifactAt(s.Dir(), mustRef(t, "alias/plan.json", data)); !errors.Is(err, ErrSymlink) {
		t.Errorf("a path through a symbolic link: %v, want ErrSymlink", err)
	}
	// A reference that does not validate.
	if _, err := ReadArtifactAt(s.Dir(), domain.ArtifactRef{}); err == nil {
		t.Error("an invalid reference is accepted")
	}
	// A Run directory that does not exist.
	if _, err := ReadArtifactAt(newRunDir(t), ref); !errors.Is(err, ErrRunNotFound) {
		t.Errorf("a missing Run directory: %v, want ErrRunNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// ListLogs
// ---------------------------------------------------------------------------

func TestListLogsFindsEveryLogWithItsSizeWhileTheLockIsHeld(t *testing.T) {
	s := newStore(t, Options{})
	if got, err := ListLogs(s.Dir()); err != nil || len(got) != 0 {
		t.Fatalf("ListLogs of a Run without logs = %v, %v", got, err)
	}
	other := domain.AttemptID("attempt-fedcba9876543210")
	paths := map[string]string{
		domain.TurnLogPath(testAttempt, 1, domain.LogStdout):                                          "out",
		domain.TurnLogPath(testAttempt, 1, domain.LogEvents):                                          "{}\n",
		domain.TurnLogPath(other, 1, domain.LogStderr):                                                "error output",
		domain.CheckLogPath(domain.BaselineCheckDir(1, "unit-tests"), domain.LogStdout):               "ok\n",
		domain.CheckLogPath(domain.SetupDir(domain.IntegrationWorktree, 1, "deps"), domain.LogStderr): "",
		domain.CheckLogPath(domain.CandidateCheckDir(other, 2, "lint"), domain.LogStdout):             "lint\n",
		domain.CheckLogPath(domain.FinalCheckDir(1, "unit-tests"), domain.LogStderr):                  "boom",
	}
	var want []LogEntry
	for rel, content := range paths {
		f, err := s.CreateLog(rel, 0)
		if err != nil {
			t.Fatalf("CreateLog(%s): %v", rel, err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		// The first log is left open, as that of a process that still runs: its size is
		// the bytes that were written so far.
		if rel != domain.TurnLogPath(testAttempt, 1, domain.LogStdout) {
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}
		want = append(want, LogEntry{Path: rel, Size: int64(len(content))})
	}
	slices.SortFunc(want, func(a, b LogEntry) int { return strings.Compare(a.Path, b.Path) })
	// Files that are no logs are not listed: an artifact beside a log, a file with the name of a log
	// in another place, a link and a directory that carry a log's name.
	mustWrite(t, filepath.Join(s.Dir(), filepath.FromSlash(domain.CheckEvidencePath(domain.BaselineCheckDir(1, "unit-tests")))), []byte("{}"))
	mustWrite(t, filepath.Join(s.Dir(), "stdout.log"), []byte("not a log of a Turn"))
	mustWrite(t, filepath.Join(s.Dir(), filepath.FromSlash(domain.TurnDir(testAttempt, 1)), "output.json"), []byte("{}"))
	target := filepath.Join(t.TempDir(), "outside.log")
	mustWrite(t, target, []byte("outside"))
	if err := os.Symlink(target, filepath.Join(s.Dir(), filepath.FromSlash(domain.TurnDir(other, 1)), "stdout.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.Dir(), filepath.FromSlash(domain.TurnDir(other, 1)), "events.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}

	before := fileSet(t, s.Dir())
	got, err := ListLogs(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("ListLogs =\n%v\nwant\n%v", got, want)
	}
	if after := fileSet(t, s.Dir()); !reflect.DeepEqual(after, before) {
		t.Errorf("ListLogs changed the Run directory:\n%v\nwas\n%v", after, before)
	}
}

// A link in the place of a top directory is not walked, and a missing Run directory is
// an error.
func TestListLogsDoesNotFollowLinksAndRefusesAMissingRun(t *testing.T) {
	s := newStore(t, Options{})
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "stdout.log"), []byte("x"))
	if err := os.Symlink(outside, filepath.Join(s.Dir(), "attempts")); err != nil {
		t.Fatal(err)
	}
	if got, err := ListLogs(s.Dir()); err != nil || len(got) != 0 {
		t.Errorf("ListLogs with a link in the place of attempts/ = %v, %v", got, err)
	}
	if _, err := ListLogs(newRunDir(t)); !errors.Is(err, ErrRunNotFound) {
		t.Errorf("a missing Run directory: %v, want ErrRunNotFound", err)
	}
}
