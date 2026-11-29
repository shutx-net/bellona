package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"sync"

	"github.com/shutx-net/bellona/internal/domain"
)

// DefaultMaxLogSize is the size cap of one Turn log when CreateLog is given no
// cap: 64 MiB (SPEC §21). Bytes beyond the cap are counted as dropped.
const DefaultMaxLogSize = 64 << 20

// ErrNotLogPath: the path is not the path of a Turn log (domain.IsTurnLogPath)
// or of a log of one run of a named command (domain.IsCheckLogPath). CreateLog
// creates nothing else.
var ErrNotLogPath = errors.New("not a Turn log path or a check log path")

// CreateLog creates the log at the Run-relative path rel, which must be a Turn
// log path or the path of a log of one run of a setup command or check
// (ErrNotLogPath otherwise; see domain.IsTurnLogPath and domain.IsCheckLogPath)
// and a valid Run path, and returns the writer for it. maxBytes is the size cap
// of the log; zero or less means DefaultMaxLogSize.
//
// The log is a new file. The missing directories above it are created as for an
// artifact (a symbolic link at any component fails with ErrSymlink), and the
// file itself is created exclusively, so that a file that exists, a symbolic
// link included, is refused: an existing file fails with an error that matches
// fs.ErrExist, a symbolic link with ErrSymlink. The file is opened for
// appending with mode 0600. The write lock is held for the creation only.
//
// The logs of a Turn and of a command are owned by the engine and are never
// artifacts: no event refers to one, Open does not verify one, and nothing reads
// one back to rebuild state, which makes a log a record for people and for
// diagnosis alone (SPEC §12). The evidence record that sits beside the logs of a
// command is an artifact. The returned LogFile holds its own file descriptor, so
// it stays usable after the Store is closed and its Close is the caller's to
// call. The directory entry of the new file is synced; the content is synced by
// Close.
func (s *Store) CreateLog(rel string, maxBytes int64) (*LogFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return nil, err
	}
	if err := domain.ValidateRunPath(rel); err != nil {
		return nil, err
	}
	if !domain.IsTurnLogPath(rel) && !domain.IsCheckLogPath(rel) {
		return nil, &PathError{Path: rel, Err: ErrNotLogPath}
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogSize
	}
	dir := path.Dir(rel)
	if err := s.ensureDirs(dir); err != nil {
		return nil, err
	}
	f, err := s.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			// O_EXCL refuses a symbolic link too, even a dangling one. Say which it was.
			if fi, lerr := s.root.Lstat(rel); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
				return nil, &PathError{Path: rel, Err: fmt.Errorf("%w: %w", ErrSymlink, err)}
			}
		}
		return nil, &PathError{Path: rel, Err: err}
	}
	if err := s.fsyncDir(dir); err != nil {
		_ = f.Close()
		return nil, &PathError{Path: rel, Err: fmt.Errorf("sync directory: %w", err)}
	}
	return &LogFile{f: f, max: maxBytes}, nil
}

// LogStats is what a LogFile knows about itself.
type LogStats struct {
	// Bytes is the number of bytes written to the file.
	Bytes int64
	// Dropped is the number of bytes that were not written: those beyond the
	// size cap, those after a write error and those written after Close.
	Dropped int64
	// Err is the first error of the file: a failed write, then a failed sync or
	// close. It is nil while the file is healthy.
	Err error
}

// LogFile is the writer of one log. It is safe for concurrent use. It
// never fails its caller and never blocks on a full cap: a log is a record, not
// an authority, so a process whose output cannot be stored must still run to
// its end.
type LogFile struct {
	mu      sync.Mutex
	f       *os.File
	max     int64
	bytes   int64
	dropped int64
	err     error // the first error; once set, nothing more is written
	closed  bool
}

// Write appends p to the log and reports that all of it was written: it always
// returns len(p) and a nil error. The bytes that fit under the size cap are
// written, and the rest is counted as dropped, as are all the bytes after the
// first write error and after Close.
func (l *LogFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := int64(len(p))
	if l.closed || l.err != nil {
		l.dropped += n
		return len(p), nil
	}
	take := min(n, max(l.max-l.bytes, 0))
	if take > 0 {
		written, err := l.f.Write(p[:take])
		l.bytes += int64(written)
		if err != nil {
			l.err = err
			l.dropped += n - int64(written)
			return len(p), nil
		}
	}
	l.dropped += n - take
	return len(p), nil
}

// Stats returns the number of bytes written and dropped so far and the first
// error of the log.
func (l *LogFile) Stats() LogStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	return LogStats{Bytes: l.bytes, Dropped: l.dropped, Err: l.err}
}

// Close syncs and closes the file and returns the first error of the log: a
// failed write, otherwise a failed sync or close. It is idempotent; later calls
// return the same error. A Write after Close counts the bytes as dropped.
func (l *LogFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		syncErr := l.f.Sync()
		closeErr := l.f.Close()
		switch {
		case l.err != nil:
		case syncErr != nil:
			l.err = syncErr
		default:
			l.err = closeErr
		}
	}
	return l.err
}
