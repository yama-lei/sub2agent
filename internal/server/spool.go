package server

import (
	"encoding/json"
	"sync"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// Spool keeps a bounded history of sequenced server->client frames so a
// reconnecting client can seamlessly replay missed PTY output.
type Spool struct {
	mu       sync.Mutex
	capBytes int
	curBytes int
	baseSeq  uint64
	lastSeq  uint64
	items    []spooledFrame
}

type spooledFrame struct {
	seq  uint64
	raw  []byte
	size int
}

// NewSpool creates a bounded frame spool.
func NewSpool(capBytes int) *Spool {
	if capBytes <= 0 {
		capBytes = 16 * 1024 * 1024
	}
	return &Spool{capBytes: capBytes}
}

// Append assigns the next sequence number, serializes env, and stores it.
func (s *Spool) Append(env proto.Envelope) (uint64, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSeq++
	env.Seq = s.lastSeq
	raw, err := json.Marshal(env)
	if err != nil {
		s.lastSeq--
		return 0, nil, err
	}
	s.items = append(s.items, spooledFrame{seq: env.Seq, raw: raw, size: len(raw)})
	s.curBytes += len(raw)
	for s.curBytes > s.capBytes && len(s.items) > 1 {
		s.curBytes -= s.items[0].size
		s.baseSeq = s.items[0].seq
		s.items = s.items[1:]
	}
	return env.Seq, raw, nil
}

// ReplaySince returns all raw frames with seq > afterSeq.
// ok is false if afterSeq has already been trimmed or is ahead of lastSeq.
func (s *Spool) ReplaySince(afterSeq uint64) ([][]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if afterSeq < s.baseSeq || afterSeq > s.lastSeq {
		return nil, false
	}
	var out [][]byte
	for _, it := range s.items {
		if it.seq > afterSeq {
			out = append(out, it.raw)
		}
	}
	return out, true
}

// Drop removes frames, so that no replay sends them.
func (s *Spool) Drop(seqs map[uint64]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]spooledFrame, 0, len(s.items))
	for _, it := range s.items {
		if seqs[it.seq] {
			s.curBytes -= it.size
		} else {
			kept = append(kept, it)
		}
	}
	s.items = kept
}
