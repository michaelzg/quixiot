package upload

import (
	"cmp"
	"container/list"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Store is an upload directory capped at maxBytes: storing a file evicts the
// oldest ones until everything fits.
//
// It lists the directory once, when opened, and after that keeps the files,
// oldest first, in memory. Listing on every upload looks harmless until the
// cap is reached: a full 1 GiB of 64 KiB uploads is 16,384 files to stat per
// upload, and a fleet's concurrent scans of one directory then slow each
// other until uploads stop altogether.
//
// The Store must be the directory's only writer. Files that something else
// adds are not counted until the next OpenStore; files that something else
// removes are noticed when their turn to be evicted comes.
type Store struct {
	dir      string
	maxBytes int64 // 0: no cap

	mu    sync.Mutex
	files map[string]*list.Element // by name; each value is a storedFile
	order *list.List               // oldest first
	bytes int64
}

type storedFile struct {
	name string
	size int64
}

// Evicted counts the files one operation removed to stay under the cap.
type Evicted struct {
	Files int
	Bytes int64
}

// OpenStore creates dir if needed, indexes the uploads already in it and
// evicts the oldest if they exceed maxBytes (0 means no cap).
func OpenStore(dir string, maxBytes int64) (*Store, Evicted, error) {
	if dir == "" {
		return nil, Evicted{}, errors.New("upload: directory is required")
	}
	if maxBytes < 0 {
		return nil, Evicted{}, errors.New("upload: storage cap must be non-negative")
	}
	s := &Store{dir: dir, maxBytes: maxBytes, files: make(map[string]*list.Element), order: list.New()}
	if err := os.MkdirAll(s.tmpDir(), 0o755); err != nil {
		return nil, Evicted{}, fmt.Errorf("upload: create directory: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, Evicted{}, fmt.Errorf("upload: read directory: %w", err)
	}
	type found struct {
		storedFile
		modTime time.Time
	}
	var existing []found
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, Evicted{}, fmt.Errorf("upload: stat %s: %w", entry.Name(), err)
		}
		existing = append(existing, found{storedFile{entry.Name(), info.Size()}, info.ModTime()})
	}
	slices.SortFunc(existing, func(a, b found) int {
		return cmp.Or(a.modTime.Compare(b.modTime), cmp.Compare(a.name, b.name))
	})
	for _, f := range existing {
		s.files[f.name] = s.order.PushBack(f.storedFile)
		s.bytes += f.size
	}
	evicted, err := s.evict()
	return s, evicted, err
}

// Bytes reports how much the stored uploads add up to.
func (s *Store) Bytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytes
}

// MaxBytes is the cap; 0 means there is none.
func (s *Store) MaxBytes() int64 { return s.maxBytes }

func (s *Store) tmpDir() string { return filepath.Join(s.dir, ".tmp") }

// createTemp opens a file for an upload in progress, on the same filesystem
// as the directory so that commit can rename it into place.
func (s *Store) createTemp(name string) (*os.File, error) {
	f, err := os.CreateTemp(s.tmpDir(), name+".*")
	if errors.Is(err, fs.ErrNotExist) { // the directory was removed under us
		if err := os.MkdirAll(s.tmpDir(), 0o755); err != nil {
			return nil, err
		}
		f, err = os.CreateTemp(s.tmpDir(), name+".*")
	}
	return f, err
}

// commit moves a finished upload into place as the newest file, replacing
// any earlier one of that name, and evicts the oldest files over the cap.
//
// The lock covers the file operations too. Otherwise a name evicted here
// could be uploaded again before its removal, and the removal would then
// delete the new file.
func (s *Store) commit(tmpPath, name string, size int64) (Evicted, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Rename(tmpPath, filepath.Join(s.dir, name)); err != nil {
		return Evicted{}, fmt.Errorf("persist upload: %w", err)
	}
	if old, ok := s.files[name]; ok {
		s.bytes -= old.Value.(storedFile).size
		s.order.Remove(old)
	}
	s.files[name] = s.order.PushBack(storedFile{name, size})
	s.bytes += size
	return s.evict()
}

// evict removes the oldest files until the rest fit, always keeping the
// newest. The caller holds mu, or is still the only one with the Store.
func (s *Store) evict() (Evicted, error) {
	var out Evicted
	for s.maxBytes > 0 && s.bytes > s.maxBytes && s.order.Len() > 1 {
		oldest := s.order.Front()
		f := oldest.Value.(storedFile)
		if err := os.Remove(filepath.Join(s.dir, f.name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return out, fmt.Errorf("evict upload %s: %w", f.name, err)
		}
		s.order.Remove(oldest)
		delete(s.files, f.name)
		s.bytes -= f.size
		out.Files++
		out.Bytes += f.size
	}
	return out, nil
}
