package storage

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// CancelRequestSchemaVersion is the schema version of cancel-request.json.
const CancelRequestSchemaVersion = 1

// CancelRequest is the content of the cancellation request file
// (domain.CancelRequestPath), which another process writes into the directory of a
// Run that a running engine holds (SPEC §15). Only the existence of the file is the
// request: the control loop of the running engine asks the Store whether it exists
// (CancelRequested) and never reads it back, so the content is a record for people
// and for diagnosis.
type CancelRequest struct {
	SchemaVersion int `json:"schemaVersion"`
	// RequestedAt is the time of the request, in UTC.
	RequestedAt time.Time `json:"requestedAt"`
}

// Validate checks the schema version and that the time is set.
func (r CancelRequest) Validate() error {
	switch {
	case r.SchemaVersion != CancelRequestSchemaVersion:
		return fmt.Errorf("the schema version is %d, want %d", r.SchemaVersion, CancelRequestSchemaVersion)
	case r.RequestedAt.IsZero():
		return errors.New("requestedAt is not set")
	case r.RequestedAt.Location() != time.UTC:
		return errors.New("requestedAt is not in UTC")
	}
	return nil
}

// openRunRoot opens the directory of a Run for a lock-free access that does not
// create, lock or change anything. The last element of runDir must be a valid Run
// ID, like for OpenRun, and the directory must exist and must not be a symbolic
// link (ErrSymlink): a link in its place would send every read and every write
// somewhere else. A missing directory, and one that is not a directory, are
// ErrRunNotFound. The caller closes the root.
func openRunRoot(runDir string) (*os.Root, error) {
	runDir = filepath.Clean(runDir)
	if _, err := runIDOf(runDir); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(runDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%w: %s", ErrRunNotFound, runDir)
	case err != nil:
		return nil, fmt.Errorf("storage: open %s: %w", runDir, err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return nil, fmt.Errorf("%w: the Run directory %s is a symbolic link", ErrSymlink, runDir)
	case !fi.IsDir():
		return nil, fmt.Errorf("%w: %s is not a directory", ErrRunNotFound, runDir)
	}
	root, err := os.OpenRoot(runDir)
	if err != nil {
		return nil, fmt.Errorf("storage: open %s: %w", runDir, err)
	}
	return root, nil
}

// RequestCancel asks the engine that holds the Run at runDir to cancel it, by
// writing cancel-request.json into the Run directory (SPEC §15, R-CLI-08). It is
// the one write that another process makes into the directory of a Run, and it
// takes no Run lock: the request file is a name that nobody but the loop of the
// holder reads, and only its existence counts.
//
// The directory must be a Run directory that exists and is not a symbolic link
// (openRunRoot) and must hold events.jsonl, so that the file never lands in a
// directory that is no Run (a *PathError for events.jsonl that matches
// fs.ErrNotExist otherwise). The file is written like an artifact: a temporary file
// in the Run directory, created exclusively and synced, renamed into place, and the
// directory synced. Its name starts with a dot, and the file is never removed, not
// even when a later step fails: an orphan is left in place like every other
// temporary file of the package.
//
// An existing request is left as it is and the call returns nil, so asking twice is
// harmless. The check and the rename are not one atomic step: two requests that race
// can both write, and the later rename replaces the earlier file with one of the same
// meaning, which no reader can tell apart. at is the time that the request records,
// in UTC.
func RequestCancel(runDir string, at time.Time) error {
	if at.IsZero() {
		return errors.New("storage: the time of the cancellation request is not set")
	}
	root, err := openRunRoot(runDir)
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // the root only held the directory open for the calls above; a close error loses nothing

	if fi, err := root.Lstat(domain.EventsPath); err != nil {
		return &PathError{Path: domain.EventsPath, Err: err}
	} else if !fi.Mode().IsRegular() {
		return &PathError{Path: domain.EventsPath, Err: ErrNotRegular}
	}
	switch _, err := root.Lstat(domain.CancelRequestPath); {
	case err == nil:
		return nil // already requested: left as it is
	case !errors.Is(err, fs.ErrNotExist):
		return &PathError{Path: domain.CancelRequestPath, Err: err}
	}

	data, err := strictjson.EncodeIndent(CancelRequest{SchemaVersion: CancelRequestSchemaVersion, RequestedAt: at.UTC().Round(0)})
	if err != nil {
		return fmt.Errorf("storage: encode the cancellation request: %w", err)
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return &PathError{Path: domain.CancelRequestPath, Err: fmt.Errorf("draw a temporary file name: %w", err)}
	}
	tmp := "." + path.Base(domain.CancelRequestPath) + ".tmp-" + hex.EncodeToString(suffix)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return &PathError{Path: domain.CancelRequestPath, Err: err}
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return &PathError{Path: domain.CancelRequestPath, Err: err}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return &PathError{Path: domain.CancelRequestPath, Err: err}
	}
	if err := f.Close(); err != nil {
		return &PathError{Path: domain.CancelRequestPath, Err: err}
	}
	if err := root.Rename(tmp, domain.CancelRequestPath); err != nil {
		return &PathError{Path: domain.CancelRequestPath, Err: err}
	}
	dir, err := root.Open(".")
	if err != nil {
		return &PathError{Path: ".", Err: fmt.Errorf("sync directory: %w", err)}
	}
	err = dir.Sync()
	if cerr := dir.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return &PathError{Path: ".", Err: fmt.Errorf("sync directory: %w", err)}
	}
	return nil
}

// CancelRequested reports whether a cancellation request exists in the Run
// directory: whether anything is named cancel-request.json there, a symbolic link
// or a file of another kind included, which is not followed or read. The control
// loop of the engine that holds the Run asks it when it starts to drive the Run and
// then at a fixed interval. It is a read of one directory entry and changes
// nothing.
func (s *Store) CancelRequested() (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.usable(); err != nil {
		return false, err
	}
	switch _, err := s.root.Lstat(domain.CancelRequestPath); {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, &PathError{Path: domain.CancelRequestPath, Err: err}
	}
}
