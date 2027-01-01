package reqlog

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Rotator is a process log file that rotates past a size and keeps a number of old files (FR-015.7).
type Rotator struct {
	path  string
	max   int64
	files int
	mu    sync.Mutex
	f     *os.File
	size  int64
}

// OpenRotator opens or creates the log file with mode 0600.
func OpenRotator(path string, maxBytes int64, files int) (*Rotator, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	r := &Rotator{path: path, max: maxBytes, files: files}
	return r, r.open()
}

func (r *Rotator) open() error {
	f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f, r.size = f, st.Size()
	return nil
}

// Write appends p, and rotates first when p would pass the size limit.
func (r *Rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.max > 0 && r.size > 0 && r.size+int64(len(p)) > r.max {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// rotate renames log.N-1 to log.N down to log to log.1, and drops the oldest.
func (r *Rotator) rotate() error {
	r.f.Close()
	if r.files <= 0 {
		os.Remove(r.path)
	} else {
		os.Remove(fmt.Sprintf("%s.%d", r.path, r.files))
		for i := r.files - 1; i >= 1; i-- {
			os.Rename(fmt.Sprintf("%s.%d", r.path, i), fmt.Sprintf("%s.%d", r.path, i+1))
		}
		os.Rename(r.path, r.path+".1")
	}
	return r.open()
}

// Close closes the file.
func (r *Rotator) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Close()
}
