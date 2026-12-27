package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/yama-lei/sub2agent/internal/controlplane"
)

const (
	// queueOffer in a hello's env_meta says that the client waits for its
	// welcome as long as pings arrive. Others give up early, so they are
	// refused at once.
	queueOffer = "queue"
	// accountWait is less than the 5 minutes an ACP client gives an agent
	// to initialize.
	accountWait = 4 * time.Minute
	queuePoll   = 500 * time.Millisecond
)

// accountQueue holds, by agent, the sessions waiting for an account, first
// come first served.
type accountQueue struct {
	mu      sync.Mutex
	waiting map[string][]*int
}

func (q *accountQueue) join(agent string) *int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting == nil {
		q.waiting = map[string][]*int{}
	}
	ticket := new(int)
	q.waiting[agent] = append(q.waiting[agent], ticket)
	return ticket
}

func (q *accountQueue) leave(agent string, ticket *int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting[agent] = slices.DeleteFunc(q.waiting[agent], func(t *int) bool { return t == ticket })
	if len(q.waiting[agent]) == 0 {
		delete(q.waiting, agent)
	}
}

func (q *accountQueue) first(agent string, ticket *int) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.waiting[agent][0] == ticket
}

// NoFreeAccount is what a client is told when no account of the agent can
// take its session. Cloud workspaces look for it to give up an idle agent.
func NoFreeAccount(agent string) string {
	return fmt.Sprintf("no %s account is free: all are in use, cooling down after a rate limit or switched off; try again later or ask your admin", agent)
}

// acquireInTurn leases an account. While all of the agent's are in use or
// cooling down, a client that offered to wait is held in a queue.
func (g *Gateway) acquireInTurn(ctx context.Context, conn *websocket.Conn, waits bool, req controlplane.LeaseRequest) (*controlplane.AccountLease, error) {
	if !waits {
		return g.acquire(ctx, req)
	}
	ticket := g.accounts.join(req.Agent)
	defer g.accounts.leave(req.Agent, ticket)
	deadline := time.Now().Add(accountWait)
	for {
		if g.accounts.first(req.Agent, ticket) {
			lease, err := g.acquire(ctx, req)
			if !errors.Is(err, controlplane.ErrNoAccount) {
				return lease, err
			}
			// Cooldowns end; an agent without any active account does not
			// get one by waiting.
			if rd, ok := g.cp.(AccountReader); ok {
				if some, err := rd.AgentReady(ctx, req.Agent, time.Now().AddDate(1, 0, 0)); err != nil || !some {
					return nil, errors.Join(controlplane.ErrNoAccount, err)
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, controlplane.ErrNoAccount
		}
		time.Sleep(queuePoll)
		// Keeps the client waiting, and fails once it is gone.
		if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
			return nil, err
		}
	}
}
