// Package runlog writes a job's output to a size-limited log file.
package runlog

import (
	"os"
	"path/filepath"
)

// MaxBytes is the most output kept for one run.
const MaxBytes = 10 << 20

const marker = "[log truncated]\n"

// Writer appends to a log file, created on the first write. After max bytes it
// writes one truncation line and drops the rest. Write never fails, so a full or
// unwritable disk cannot stop the job; check Err afterwards. Not safe for concurrent use.
type Writer struct {
	path      string
	max, size int64
	f         *os.File
	lastNL    bool
	done      bool // truncated or failed: further writes are dropped
	err       error
}

func New(path string, max int64) *Writer { return &Writer{path: path, max: max, lastNL: true} }

func (w *Writer) Write(p []byte) (int, error) {
	n := len(p)
	if w.done || n == 0 {
		return n, nil
	}
	if room := w.max - w.size; int64(len(p)) > room {
		w.put(p[:room])
		if !w.lastNL {
			w.put([]byte("\n"))
		}
		w.put([]byte(marker))
		w.done = true
		return n, nil
	}
	w.put(p)
	return n, nil
}

func (w *Writer) put(p []byte) {
	if w.done || len(p) == 0 {
		return
	}
	if w.f == nil {
		if w.err = os.MkdirAll(filepath.Dir(w.path), 0o700); w.err == nil {
			w.f, w.err = os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		}
		if w.err != nil {
			w.done = true
			return
		}
	}
	m, err := w.f.Write(p)
	w.size += int64(m)
	if m > 0 {
		w.lastNL = p[m-1] == '\n'
	}
	if err != nil {
		w.err, w.done = err, true
	}
}

// Close closes the file; it is safe to call when nothing was written.
func (w *Writer) Close() error {
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	if w.err == nil {
		w.err = err
	}
	return err
}

// Err is the first error met while creating, writing or closing the file.
func (w *Writer) Err() error { return w.err }

// Size is the number of bytes written to the file, truncation line included.
func (w *Writer) Size() int64 { return w.size }
