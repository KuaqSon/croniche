package secret

import (
	"bytes"
	"io"
	"slices"
	"strings"
)

type masker struct {
	w       io.Writer
	secrets []string // trimmed, non-empty, longest first
	maxLen  int
	buf     []byte // unresolved tail, shorter than maxLen between writes
}

// NewMasker returns a writer that replaces every secret with "***" before
// passing data to w, even when a secret is split across writes. Close flushes
// the held tail and does not close w.
func NewMasker(w io.Writer, secrets []string) io.WriteCloser {
	m := &masker{w: w}
	for _, s := range secrets {
		if s = strings.TrimSpace(s); s != "" {
			m.secrets = append(m.secrets, s)
		}
	}
	slices.SortFunc(m.secrets, func(a, b string) int { return len(b) - len(a) })
	if len(m.secrets) > 0 {
		m.maxLen = len(m.secrets[0])
	}
	return m
}

func (m *masker) Write(p []byte) (int, error) {
	if err := m.process(p, false); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (m *masker) Close() error { return m.process(nil, true) }

// process decides a position only once maxLen bytes follow it (or on close),
// so a secret cut between writes is never partly emitted.
func (m *masker) process(p []byte, closing bool) error {
	m.buf = append(m.buf, p...)
	var out []byte
	i := 0
	for i < len(m.buf) && (closing || i+m.maxLen <= len(m.buf)) {
		n := 0
		for _, s := range m.secrets {
			if bytes.HasPrefix(m.buf[i:], []byte(s)) {
				n = len(s)
				break
			}
		}
		if n > 0 {
			out = append(out, "***"...)
			i += n
		} else {
			out = append(out, m.buf[i])
			i++
		}
	}
	m.buf = append(m.buf[:0], m.buf[i:]...)
	if len(out) == 0 {
		return nil
	}
	_, err := m.w.Write(out)
	return err
}
