// Package logs records each deploy's build log and fans it out to any
// number of live readers (the dashboard over SSE, the git client through
// the post-receive hook).
//
// A running log is held in memory and appended to a file; once finished,
// readers get it from the file. Readers never miss or duplicate lines: each
// keeps its own index into the line slice and waits on a channel that is
// closed (and replaced) on every append.
package logs

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Hub struct {
	dir  string
	mu   sync.Mutex
	live map[string]*Log
}

func NewHub(dir string) (*Hub, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Hub{dir: dir, live: map[string]*Log{}}, nil
}

func (h *Hub) path(id string) string { return filepath.Join(h.dir, id+".log") }

// Open starts the log for a deploy.
func (h *Hub) Open(id string) (*Log, error) {
	f, err := os.OpenFile(h.path(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	l := &Log{f: f, notify: make(chan struct{})}
	l.onClose = func() {
		// Keep it in memory briefly so readers that are catching up finish
		// from memory; then the file is the source.
		time.AfterFunc(time.Minute, func() {
			h.mu.Lock()
			if h.live[id] == l {
				delete(h.live, id)
			}
			h.mu.Unlock()
		})
	}
	h.mu.Lock()
	h.live[id] = l
	h.mu.Unlock()
	return l, nil
}

func (h *Hub) Remove(id string) { _ = os.Remove(h.path(id)) }

// Follow calls fn with every line of the deploy's log, then with each new
// line until the log is closed or ctx ends. It returns nil once the log is
// complete.
func (h *Hub) Follow(ctx context.Context, id string, fn func(line string) error) error {
	h.mu.Lock()
	l := h.live[id]
	h.mu.Unlock()
	if l == nil {
		return h.replay(id, fn)
	}
	i := 0
	for {
		l.mu.Lock()
		lines := l.lines[i:]
		done, ch := l.done, l.notify
		l.mu.Unlock()
		for _, s := range lines {
			if err := fn(s); err != nil {
				return err
			}
		}
		i += len(lines)
		if done {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (h *Hub) replay(id string, fn func(string) error) error {
	f, err := os.Open(h.path(id))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		if err := fn(sc.Text()); err != nil {
			return err
		}
	}
	return sc.Err()
}

// Log is one deploy's log. It is an io.Writer: bytes are split into lines
// on \n and \r (so progress bars become lines rather than one long blob).
type Log struct {
	mu      sync.Mutex
	f       *os.File
	lines   []string
	partial []byte
	lastCR  bool
	done    bool
	notify  chan struct{}
	onClose func()
}

func (l *Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return len(p), nil
	}
	added := false
	for _, b := range p {
		switch {
		case b == '\n' && l.lastCR:
			// The \n of a \r\n pair: the line was already emitted.
		case b == '\n' || b == '\r':
			if len(l.partial) > 0 || b == '\n' {
				l.appendLocked(string(l.partial))
				added = true
			}
			l.partial = l.partial[:0]
		default:
			l.partial = append(l.partial, b)
		}
		l.lastCR = b == '\r'
	}
	if added {
		l.wakeLocked()
	}
	return len(p), nil
}

// Printf writes one line, marked as coming from minipaas itself.
func (l *Log) Printf(format string, a ...any) {
	_, _ = l.Write([]byte("-----> " + strings.TrimRight(fmt.Sprintf(format, a...), "\n") + "\n"))
}

func (l *Log) appendLocked(s string) {
	l.lines = append(l.lines, s)
	_, _ = l.f.WriteString(s + "\n")
}

func (l *Log) wakeLocked() {
	close(l.notify)
	l.notify = make(chan struct{})
}

// Close flushes a trailing partial line and wakes every reader for the last time.
func (l *Log) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return
	}
	if len(l.partial) > 0 {
		l.appendLocked(string(l.partial))
		l.partial = nil
	}
	l.done = true
	_ = l.f.Close()
	l.wakeLocked()
	if l.onClose != nil {
		l.onClose()
	}
}
