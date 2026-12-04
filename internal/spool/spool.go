// Package spool is a crash-safe on-disk queue of messages awaiting delivery.
// Each message is stored as <id>.eml (raw bytes) plus <id>.json (Entry).
package spool

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Entry is the metadata stored next to each raw message.
type Entry struct {
	ID          string    `json:"id"`
	From        string    `json:"from"`
	To          string    `json:"to"`
	Size        int64     `json:"size"`
	ReceivedAt  time.Time `json:"received_at"`
	SpooledAt   time.Time `json:"spooled_at"`
	Attempts    int       `json:"attempts"`
	NextAttempt time.Time `json:"next_attempt"`
	LastError   string    `json:"last_error,omitempty"`
	FailedAt    time.Time `json:"failed_at,omitzero"`
}

// Kind selects a spool area.
type Kind string

const (
	Queued Kind = "queue"
	Failed Kind = "failed"
)

const (
	doneDir  = "done" // tombstones of delivered messages and seen dedup keys
	tmpDir   = "tmp"
	stateDir = "state"
)

var (
	// ErrExists is returned by Put when the id was already spooled or delivered.
	ErrExists = errors.New("message already spooled")
	// ErrLocked is returned by Open when another process owns the spool.
	ErrLocked = errors.New("spool is locked by another process")

	idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// Spool is safe for concurrent use within one process; Open takes an
// exclusive file lock so only one process uses a directory.
type Spool struct {
	dir  string
	mu   sync.Mutex
	lock *os.File
}

// Open creates (if needed) and locks a spool directory.
func Open(dir string) (*Spool, error) {
	for _, sub := range []string{tmpDir, string(Queued), string(Failed), doneDir, stateDir} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	lf, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(lf); err != nil {
		lf.Close()
		return nil, fmt.Errorf("%w: %s", ErrLocked, dir)
	}
	s := &Spool{dir: dir, lock: lf}
	if err := s.repair(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens a spool without taking the lock.
func OpenReadOnly(dir string) (*Spool, error) {
	if _, err := os.Stat(filepath.Join(dir, string(Queued))); err != nil {
		return nil, err
	}
	return &Spool{dir: dir}, nil
}

// Close releases the directory lock.
func (s *Spool) Close() error {
	if s.lock == nil {
		return nil
	}
	err := s.lock.Close()
	s.lock = nil
	return err
}

// Dir returns the spool root.
func (s *Spool) Dir() string { return s.dir }

// StatePath returns the path of a state file kept beside the spool.
func (s *Spool) StatePath(name string) string { return filepath.Join(s.dir, stateDir, name) }

func (s *Spool) path(k Kind, id, ext string) string {
	return filepath.Join(s.dir, string(k), id+ext)
}

func (s *Spool) tombstone(id string) string { return filepath.Join(s.dir, doneDir, id) }

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Has reports whether id is queued, failed, or recently delivered.
func (s *Spool) Has(id string) bool {
	return exists(s.path(Queued, id, ".json")) || exists(s.path(Failed, id, ".json")) || exists(s.tombstone(id))
}

// Seen reports whether a de-duplication key was recorded (see MarkSeen).
func (s *Spool) Seen(key string) bool {
	return idPattern.MatchString(key) && exists(s.tombstone("seen-"+key))
}

// MarkSeen records a de-duplication key; it is pruned like tombstones.
func (s *Spool) MarkSeen(key string) error {
	if !idPattern.MatchString(key) {
		return fmt.Errorf("spool: invalid key %q", key)
	}
	return writeSync(s.tombstone("seen-"+key), nil)
}

// Put durably stores a new message. It returns ErrExists for duplicates.
func (s *Spool) Put(e Entry, raw []byte) error {
	if !idPattern.MatchString(e.ID) {
		return fmt.Errorf("spool: invalid id %q", e.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Has(e.ID) {
		return ErrExists
	}
	meta, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	tmpEml := filepath.Join(s.dir, tmpDir, e.ID+".eml")
	tmpJSON := filepath.Join(s.dir, tmpDir, e.ID+".json")
	if err := writeSync(tmpEml, raw); err != nil {
		return err
	}
	if err := writeSync(tmpJSON, meta); err != nil {
		os.Remove(tmpEml)
		return err
	}
	if err := os.Rename(tmpEml, s.path(Queued, e.ID, ".eml")); err != nil {
		return err
	}
	if err := os.Rename(tmpJSON, s.path(Queued, e.ID, ".json")); err != nil {
		return err
	}
	return syncDir(filepath.Join(s.dir, string(Queued)))
}

// List returns all entries of a kind, oldest first.
func (s *Spool) List(k Kind) ([]Entry, error) {
	names, err := filepath.Glob(filepath.Join(s.dir, string(k), "*.json"))
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(names))
	for _, n := range names {
		e, err := readEntry(n)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // removed concurrently
			}
			return nil, err
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b Entry) int {
		if c := a.NextAttempt.Compare(b.NextAttempt); c != 0 {
			return c
		}
		return a.SpooledAt.Compare(b.SpooledAt)
	})
	return out, nil
}

// Due returns queued entries whose next attempt is not after now.
func (s *Spool) Due(now time.Time, skip func(id string) bool, limit int) ([]Entry, error) {
	all, err := s.List(Queued)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range all {
		if e.NextAttempt.After(now) || (skip != nil && skip(e.ID)) {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Get reads one entry.
func (s *Spool) Get(k Kind, id string) (Entry, error) {
	if !idPattern.MatchString(id) {
		return Entry{}, fmt.Errorf("spool: invalid id %q", id)
	}
	return readEntry(s.path(k, id, ".json"))
}

// Raw opens the raw message file of an entry.
func (s *Spool) Raw(k Kind, id string) (*os.File, error) {
	return os.Open(s.path(k, id, ".eml"))
}

// Update rewrites a queued entry's metadata (e.g. after a failed attempt).
func (s *Spool) Update(e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeEntry(Queued, e)
}

// Complete removes a delivered message and leaves a de-duplication tombstone.
func (s *Spool) Complete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := writeSync(s.tombstone(id), nil); err != nil {
		return err
	}
	if err := os.Remove(s.path(Queued, id, ".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Remove(s.path(Queued, id, ".eml")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Fail moves a queued message to the failed area.
func (s *Spool) Fail(e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.FailedAt.IsZero() {
		e.FailedAt = time.Now().UTC()
	}
	if err := os.Rename(s.path(Queued, e.ID, ".eml"), s.path(Failed, e.ID, ".eml")); err != nil {
		return err
	}
	if err := s.writeEntry(Failed, e); err != nil {
		return err
	}
	if err := os.Remove(s.path(Queued, e.ID, ".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDir(filepath.Join(s.dir, string(Failed)))
}

// Requeue moves a failed message back to the queue for immediate delivery.
func (s *Spool) Requeue(id string) error {
	e, err := s.Get(Failed, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e.Attempts = 0
	e.NextAttempt = time.Now().UTC()
	e.FailedAt = time.Time{}
	if err := os.Rename(s.path(Failed, id, ".eml"), s.path(Queued, id, ".eml")); err != nil {
		return err
	}
	if err := s.writeEntry(Queued, e); err != nil {
		return err
	}
	return os.Remove(s.path(Failed, id, ".json"))
}

// SavePoison keeps an undecodable queue message in the failed area.
func (s *Spool) SavePoison(name string, data []byte) (string, error) {
	safe := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return r
		}
		return '_'
	}, name)
	if len(safe) > 128 {
		safe = safe[:128]
	}
	p := filepath.Join(s.dir, string(Failed), "poison-"+safe+".bin")
	return p, WriteFileAtomic(p, data)
}

// Stats returns the number and total size of queued raw messages.
func (s *Spool) Stats() (count int, size int64, err error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, string(Queued)))
	if err != nil {
		return 0, 0, err
	}
	for _, de := range entries {
		if !strings.HasSuffix(de.Name(), ".eml") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		count++
		size += info.Size()
	}
	return count, size, nil
}

// PruneDone deletes tombstones older than maxAge.
func (s *Spool) PruneDone(maxAge time.Duration) (int, error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, doneDir))
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	n := 0
	for _, de := range entries {
		info, err := de.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if os.Remove(filepath.Join(s.dir, doneDir, de.Name())) == nil {
			n++
		}
	}
	return n, nil
}

// repair cleans up after a crash: staging files and half-moved messages.
func (s *Spool) repair() error {
	tmp, err := os.ReadDir(filepath.Join(s.dir, tmpDir))
	if err != nil {
		return err
	}
	for _, de := range tmp {
		os.Remove(filepath.Join(s.dir, tmpDir, de.Name()))
	}
	queued, err := os.ReadDir(filepath.Join(s.dir, string(Queued)))
	if err != nil {
		return err
	}
	for _, de := range queued {
		name := de.Name()
		id, ext := strings.TrimSuffix(name, filepath.Ext(name)), filepath.Ext(name)
		switch ext {
		case ".eml":
			// Put renames .eml before .json; a lone .eml was never acked and
			// will be redelivered by the queue.
			if !exists(s.path(Queued, id, ".json")) {
				os.Remove(s.path(Queued, id, ".eml"))
			}
		case ".json":
			if exists(s.path(Queued, id, ".eml")) {
				continue
			}
			// Fail() moved the .eml but crashed before finishing.
			if exists(s.path(Failed, id, ".eml")) && !exists(s.path(Failed, id, ".json")) {
				if err := os.Rename(s.path(Queued, id, ".json"), s.path(Failed, id, ".json")); err != nil {
					return err
				}
				continue
			}
			os.Remove(s.path(Queued, id, ".json"))
		}
	}
	return nil
}

func (s *Spool) writeEntry(k Kind, e Entry) error {
	meta, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path(k, e.ID, ".json"), meta)
}

func readEntry(path string) (Entry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Entry{}, err
	}
	var e Entry
	if err := json.Unmarshal(b, &e); err != nil {
		return Entry{}, fmt.Errorf("spool: %s: %w", path, err)
	}
	return e, nil
}

// WriteFileAtomic writes data to path via a synced temporary file + rename.
func WriteFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := writeSync(tmp, data); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(path))
}

func writeSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}
