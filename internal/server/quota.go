package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/netproxy"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/sandbox"
	"github.com/yama-lei/sub2agent/internal/usage"
)

// quotaReadTimeout bounds one quota read: the CLI's start, its sign-in
// renewal and one round trip (a codex ping is one short model turn).
const quotaReadTimeout = 2 * time.Minute

// quotaState throttles the reads after use and keeps one read per account
// in flight.
type quotaState struct {
	mu       sync.Mutex
	last     map[string]time.Time // account → last read after use started
	inFlight map[string]bool
	wg       sync.WaitGroup
}

// quotaAfterUse reads a claude or agy account's quota in the background
// once a session released it, at most once per cfg.QuotaAfterUse.
func (g *Gateway) quotaAfterUse(accountID, agent string) {
	if g.quotaEvery == 0 || (agent != "claude" && agent != "agy") {
		return
	}
	if _, ok := g.cp.(QuotaStore); !ok {
		return
	}
	now := time.Now()
	g.quota.mu.Lock()
	if g.quota.last == nil {
		g.quota.last = map[string]time.Time{}
	}
	if t, ok := g.quota.last[accountID]; ok && now.Sub(t) < g.quotaEvery {
		g.quota.mu.Unlock()
		return
	}
	g.quota.last[accountID] = now
	g.quota.mu.Unlock()
	g.quota.wg.Add(1)
	go func() {
		defer g.quota.wg.Done()
		if err := g.readQuota(context.Background(), accountID, agent); err != nil {
			log.Printf("sub2agentd: quota of account %s: %v", accountID, err)
		}
	}()
}

// WaitQuotaReads waits for the background quota reads in flight.
func (g *Gateway) WaitQuotaReads() { g.quota.wg.Wait() }

// readQuota reads one account's quota with its agent's own CLI, run in
// the account's sandbox like a session (only its sign-in, only its proxy),
// and stores the reading or why it failed.
func (g *Gateway) readQuota(ctx context.Context, accountID, agent string) error {
	qs, ok := g.cp.(QuotaStore)
	if !ok {
		return errors.New("this server keeps no quota")
	}
	g.quota.mu.Lock()
	if g.quota.inFlight == nil {
		g.quota.inFlight = map[string]bool{}
	}
	if g.quota.inFlight[accountID] {
		g.quota.mu.Unlock()
		return nil // the read in flight answers this one too
	}
	g.quota.inFlight[accountID] = true
	g.quota.mu.Unlock()
	defer func() {
		g.quota.mu.Lock()
		delete(g.quota.inFlight, accountID)
		g.quota.mu.Unlock()
	}()

	windows, err := g.runQuotaRead(ctx, qs, accountID, agent)
	if errors.Is(err, controlplane.ErrAccountBusy) || errors.Is(err, controlplane.ErrNoAccount) {
		return err // nothing was read; the last reading stands as it was
	}
	at := time.Now()
	if err != nil {
		if serr := qs.SaveQuota(context.Background(), accountID, nil, err.Error(), at); serr != nil {
			log.Printf("sub2agentd: save quota error of account %s: %v", accountID, serr)
		}
		return err
	}
	return qs.SaveQuota(context.Background(), accountID, windows, "", at)
}

func (g *Gateway) runQuotaRead(ctx context.Context, qs QuotaStore, accountID, agent string) ([]proto.QuotaWindow, error) {
	if !drivers.QuotaReadable(agent) {
		return nil, fmt.Errorf("%s has no quota read", agent)
	}
	if g.cfg.Binaries[agent] == "" {
		return nil, fmt.Errorf("this server has no %s binary", agent)
	}
	lease, err := qs.LeaseAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if lease.Agent != agent {
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseNormal)
		return nil, fmt.Errorf("account %s is a %s account", accountID, lease.Agent)
	}
	reason := controlplane.ReleaseNormal
	defer func() { _ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, reason) }()

	if rn, ok := g.cp.(SignInRenewer); ok && g.renew != nil && len(lease.Credentials) > 0 {
		creds, err := rn.RenewSignIn(ctx, accountID, g.renew)
		var refused *controlplane.Refused
		switch {
		case errors.As(err, &refused):
			reason = controlplane.ReleaseAuthFailed
			return nil, fmt.Errorf("signed out: %s", refused.Msg)
		case err != nil:
			log.Printf("sub2agentd: renewing account %s for a quota read: %v (going on with its stored sign-in)", accountID, err)
		default:
			lease.Credentials = creds
		}
	}

	root, err := os.MkdirTemp("", "sub2agent-quota-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	home, work := filepath.Join(root, "home"), filepath.Join(root, "work")
	for _, d := range []string{home, work} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, err
		}
	}
	if err := sandbox.SeedAccountHome(home, work, lease.ConfigDir, agent, lease.Credentials, lease.Env); err != nil {
		return nil, err
	}
	creds := sandbox.WatchCredentials(home, agent, lease.Credentials)
	defer func() {
		if changed := creds.Changes(); len(changed) > 0 {
			if err := g.cp.StoreCredentials(context.Background(), accountID, changed); err != nil {
				log.Printf("sub2agentd: store refreshed credentials of account %s: %v", accountID, err)
			} else {
				creds.Commit(changed)
			}
		}
	}()

	upstream := lease.ProxyURL
	if upstream == "" {
		upstream = HostProxyURL()
	}
	egressSock := filepath.Join(root, "egress.sock")
	egress, err := netproxy.StartEgress(egressSock, upstream, !g.cfg.Sandbox.BlockPrivateNet)
	if err != nil {
		return nil, fmt.Errorf("egress proxy: %w", err)
	}
	defer egress.Close()
	netw := sandbox.Network{SelfExe: g.selfExe, EgressSocket: egressSock}
	if g.cfg.Sandbox.Engine == "none" {
		if netw.HostProxyURL, err = egress.ListenTCP(); err != nil {
			return nil, err
		}
	}

	spec, err := drivers.QuotaSpec(agent, g.cfg.Binaries[agent], home, work, os.Geteuid() == 0)
	if err != nil {
		return nil, err
	}
	spec.Env["PATH"] = os.Getenv("PATH")
	spec.Env["TERM"] = "dumb"
	for k, v := range lease.Env {
		spec.Env[k] = v
	}
	var meter *usage.Meter
	if agent == "codex" {
		meter = usage.New(agent, home)
		meter.Skip()
	}
	var roBinds []string
	if g.selfExe != "" {
		roBinds = append(roBinds, g.selfExe)
	}
	cmd, err := sandbox.BuildCommand(g.cfg.Sandbox, spec, []string{root}, roBinds, netw)
	if err != nil {
		return nil, err
	}
	out, runErr := runBounded(ctx, cmd, quotaReadTimeout)

	switch agent {
	case "claude":
		w, err := drivers.ParseClaudeQuota(out.stdout)
		return w, withStderr(err, runErr, out.stderr)
	case "agy":
		w, err := drivers.ParseAgyQuota(out.stdout)
		return w, withStderr(err, runErr, out.stderr)
	default: // codex: the ping's rate limits, as its rollout recorded them
		_, w := meter.Pass()
		if w == nil {
			return nil, withStderr(errors.New("codex recorded no rate limits"), runErr, out.stderr)
		}
		return w, nil
	}
}

type cmdOutput struct{ stdout, stderr []byte }

// runBounded runs cmd with no stdin, killing it after timeout or when ctx
// ends.
func runBounded(ctx context.Context, cmd *exec.Cmd, timeout time.Duration) (cmdOutput, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdin = nil
	cmd.Stdout = &limited{b: &stdout, n: 4 << 20}
	cmd.Stderr = &limited{b: &stderr, n: 64 << 10}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return cmdOutput{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t := time.NewTimer(timeout)
	defer t.Stop()
	var err error
	select {
	case err = <-done:
	case <-t.C:
		_ = cmd.Process.Kill()
		<-done
		err = fmt.Errorf("gave no answer in %s", timeout)
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done
		err = ctx.Err()
	}
	return cmdOutput{stdout.Bytes(), stderr.Bytes()}, err
}

// limited keeps the first n bytes written and drops the rest.
type limited struct {
	b *bytes.Buffer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.n - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// withStderr says why a read failed: the parse error, and the CLI's own
// failure and last words when it failed.
func withStderr(parseErr, runErr error, stderr []byte) error {
	if parseErr == nil {
		return nil
	}
	if runErr == nil {
		return parseErr
	}
	msg := fmt.Sprintf("%v (the CLI: %v", parseErr, runErr)
	if s := bytes.TrimSpace(stderr); len(s) > 0 {
		if len(s) > 300 {
			s = s[len(s)-300:]
		}
		msg += ": " + string(s)
	}
	return errors.New(msg + ")")
}

// handleQuota answers GET /v1/quota: the last quota reading of every
// account of the agents the key may use. Account names (which carry the
// vendor sign-in's email) only for an admin key; "#1", "#2"... otherwise.
func (g *Gateway) handleQuota(w http.ResponseWriter, r *http.Request) {
	p, qs, ok := g.quotaRequest(w, r)
	if !ok {
		return
	}
	writeQuotas(w, r.Context(), qs, p)
}

// handleQuotaRefresh answers POST /v1/quota/refresh, an admin's read now:
// of one account, one agent's accounts, or every account. It waits for
// the reads and answers like GET /v1/quota.
func (g *Gateway) handleQuotaRefresh(w http.ResponseWriter, r *http.Request) {
	p, qs, ok := g.quotaRequest(w, r)
	if !ok {
		return
	}
	if !p.Admin {
		http.Error(w, "only an admin key may read quotas now", http.StatusForbidden)
		return
	}
	var req proto.QuotaRefreshRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
	}
	all, err := qs.AccountQuotas(r.Context())
	if err != nil {
		internalError(w, "quota", err)
		return
	}
	var wg sync.WaitGroup
	matched := false
	for _, a := range all {
		if !drivers.QuotaReadable(a.Agent) || (req.Agent != "" && a.Agent != req.Agent) || (req.Account != "" && a.Name != req.Account && a.AccountID != req.Account) {
			continue
		}
		matched = true
		wg.Add(1)
		go func(id, agent string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), quotaReadTimeout+30*time.Second)
			defer cancel()
			if err := g.readQuota(ctx, id, agent); err != nil {
				log.Printf("sub2agentd: quota of account %s: %v", id, err)
			}
		}(a.AccountID, a.Agent)
	}
	if !matched && (req.Agent != "" || req.Account != "") {
		http.Error(w, "no such active account with a quota read", http.StatusNotFound)
		return
	}
	wg.Wait()
	writeQuotas(w, r.Context(), qs, p)
}

func (g *Gateway) quotaRequest(w http.ResponseWriter, r *http.Request) (*controlplane.Principal, QuotaStore, bool) {
	p, _, ok := g.accountRequest(w, r)
	if !ok {
		return nil, nil, false
	}
	qs, ok := g.cp.(QuotaStore)
	if !ok {
		http.Error(w, "this server keeps no quota", http.StatusNotFound)
		return nil, nil, false
	}
	return p, qs, true
}

func writeQuotas(w http.ResponseWriter, ctx context.Context, qs QuotaStore, p *controlplane.Principal) {
	all, err := qs.AccountQuotas(ctx)
	if err != nil {
		internalError(w, "quota", err)
		return
	}
	out := proto.QuotaResponse{Accounts: []proto.AccountQuota{}}
	n := map[string]int{}
	for _, a := range all {
		if !drivers.QuotaReadable(a.Agent) || (len(p.AllowedAgents) > 0 && !slices.Contains(p.AllowedAgents, a.Agent)) {
			continue
		}
		n[a.Agent]++
		name := "#" + strconv.Itoa(n[a.Agent])
		if p.Admin {
			name = a.Name
		}
		windows := a.Windows
		if windows == nil {
			windows = []proto.QuotaWindow{}
		}
		out.Accounts = append(out.Accounts, proto.AccountQuota{
			Agent: a.Agent, Account: name, ReadAt: a.ReadAt, TriedAt: a.TriedAt, Error: a.Error, Windows: windows,
		})
	}
	writeJSON(w, out)
}
