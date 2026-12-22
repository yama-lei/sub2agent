package workspace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"
)

// Event is one entry of a workspace's timeline.
type Event struct {
	Seq  uint64          `json:"seq"`
	Time int64           `json:"time"` // unix milliseconds
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// maxLogBytes bounds one workspace's timeline on disk.
const maxLogBytes = 64 << 20

// eventLog is a workspace's append-only timeline: a JSON line per event,
// kept in memory once read.
type eventLog struct {
	path string

	mu     sync.Mutex
	loaded bool
	events []Event
	size   int
	subs   map[chan struct{}]struct{}
	closed bool
}

func newEventLog(path string) *eventLog {
	return &eventLog{path: path, subs: map[chan struct{}]struct{}{}}
}

func (l *eventLog) loadLocked() {
	if l.loaded {
		return
	}
	l.loaded = true
	f, err := os.Open(l.path)
	if err != nil {
		return
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		var e Event
		// A line cut short by a crash is dropped.
		if err == nil && json.Unmarshal(line, &e) == nil {
			l.events = append(l.events, e)
			l.size += len(line)
		}
		if err != nil {
			return
		}
	}
}

// add appends one event and wakes the subscribers.
func (l *eventLog) add(typ string, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.loadLocked()
	e := Event{Seq: 1, Time: time.Now().UnixMilli(), Type: typ, Data: raw}
	if n := len(l.events); n > 0 {
		e.Seq = l.events[n-1].Seq + 1
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	line = append(bytes.TrimSpace(line), '\n')
	// Past the bound only what closes things is kept, within a small
	// reserve, so a runaway agent cannot fill the disk.
	limit := maxLogBytes
	switch typ {
	case "turn_end", "status", "permission_resolved":
		limit += 1 << 20
	}
	if l.size+len(line) > limit {
		return
	}
	l.events = append(l.events, e)
	l.size += len(line)
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err == nil {
		_, err = f.Write(line)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		log.Printf("workspace log %s: %v", l.path, err)
	}
	for c := range l.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// unload frees the events of a log nobody follows; they stay on disk.
func (l *eventLog) unload() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.subs) == 0 {
		l.events, l.size, l.loaded = nil, 0, false
	}
}

// after returns the events newer than seq.
func (l *eventLog) after(seq uint64) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	i := len(l.events)
	for i > 0 && l.events[i-1].Seq > seq {
		i--
	}
	return append([]Event(nil), l.events[i:]...)
}

// subscribe returns a channel that receives after new events, closed when
// the log is.
func (l *eventLog) subscribe() (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		close(c)
		return c, func() {}
	}
	l.subs[c] = struct{}{}
	return c, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.subs, c)
	}
}

func (l *eventLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for c := range l.subs {
		close(c)
		delete(l.subs, c)
	}
}
