package workspace

import (
	"context"
	"sync"
)

const (
	maxWorkspaces = 200 // per user
	maxExecs      = 4   // commands at once, per user
)

// slots counts what each user has running.
type slots struct {
	mu sync.Mutex
	m  map[string]chan struct{}
}

func (s *slots) of(user string, n int) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]chan struct{}{}
	}
	c := s.m[user]
	if c == nil {
		c = make(chan struct{}, max(n, 1))
		s.m[user] = c
	}
	return c
}

func (s *slots) acquire(ctx context.Context, user string, n int) (func(), error) {
	c := s.of(user, n)
	select {
	case c <- struct{}{}:
		return func() { <-c }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *slots) try(user string, n int) (func(), bool) {
	c := s.of(user, n)
	select {
	case c <- struct{}{}:
		return func() { <-c }, true
	default:
		return nil, false
	}
}
