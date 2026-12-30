package server

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// AccountReader is what GET /v1/me and /v1/usage read from the control
// plane (dev-docs/spec.md §3.6). Every read is scoped to one user ID,
// which comes only from the authenticated key.
type AccountReader interface {
	UserIdentity(ctx context.Context, userID string) (name, email string, err error)
	SpentSince(ctx context.Context, userID string, since time.Time) (float64, error)
	AgentReady(ctx context.Context, agent string, now time.Time) (bool, error)
	UsageSince(ctx context.Context, userID string, since time.Time) (map[string]proto.UsageTotals, []proto.UsageModel, error)
}

// accountRequest authenticates the Bearer key and returns its principal
// and the reader, or writes the error and returns ok=false.
func (g *Gateway) accountRequest(w http.ResponseWriter, r *http.Request) (*controlplane.Principal, AccountReader, bool) {
	w.Header().Set("Cache-Control", "no-store")
	token := bearer(r)
	principal, err := g.cp.Authenticate(r.Context(), token)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, nil, false
	}
	rd, ok := g.cp.(AccountReader)
	if !ok {
		http.Error(w, "this server keeps no account data", http.StatusNotFound)
		return nil, nil, false
	}
	return principal, rd, true
}

// bearer is the key a request carries.
func bearer(r *http.Request) string {
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func internalError(w http.ResponseWriter, what string, err error) {
	log.Printf("sub2agentd: %s: %v", what, err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// configuredAgents are the agents this server has a binary for, sorted.
func (g *Gateway) configuredAgents() []string {
	var out []string
	for a, bin := range g.cfg.Binaries {
		if strings.TrimSpace(bin) != "" {
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out
}

func (g *Gateway) handleMe(w http.ResponseWriter, r *http.Request) {
	p, rd, ok := g.accountRequest(w, r)
	if !ok {
		return
	}
	ctx, now := r.Context(), time.Now()
	name, email, err := rd.UserIdentity(ctx, p.UserID)
	if err != nil {
		internalError(w, "me", err)
		return
	}
	day := controlplane.DayStart(now)
	spent, err := rd.SpentSince(ctx, p.UserID, day)
	if err != nil {
		internalError(w, "me", err)
		return
	}
	out := proto.MeResponse{
		User: name, Email: email, Admin: p.Admin, Sync: p.Sync,
		DailyBudgetUSD: p.DailyBudget, SpentTodayUSD: spent, DayStart: day.Unix(),
		Agents: []proto.AgentStatus{},
	}
	for _, a := range g.configuredAgents() {
		supportsACP := g.acpDriver(a).SupportsMode(proto.ModeACP)
		st := proto.AgentStatus{Name: a, ACP: &supportsACP, Allowed: len(p.AllowedAgents) == 0 || slices.Contains(p.AllowedAgents, a)}
		if st.Allowed {
			if st.Ready, err = rd.AgentReady(ctx, a, now); err != nil {
				internalError(w, "me", err)
				return
			}
		}
		out.Agents = append(out.Agents, st)
	}
	writeJSON(w, out)
}

func (g *Gateway) handleUsage(w http.ResponseWriter, r *http.Request) {
	days := proto.UsageDefaultDays
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > proto.UsageMaxDays {
			http.Error(w, "days: want 1 to 90", http.StatusBadRequest)
			return
		}
		days = n
	}
	p, rd, ok := g.accountRequest(w, r)
	if !ok {
		return
	}
	today := controlplane.DayStart(time.Now())
	since := today.AddDate(0, 0, -(days - 1))
	byDay, models, err := rd.UsageSince(r.Context(), p.UserID, since)
	if err != nil {
		internalError(w, "usage", err)
		return
	}
	out := proto.UsageResponse{Since: since.Unix(), Models: models}
	for d := since; !d.After(today); d = d.AddDate(0, 0, 1) {
		key := d.Format("2006-01-02")
		out.Days = append(out.Days, proto.UsageDay{Date: key, UsageTotals: byDay[key]})
	}
	writeJSON(w, out)
}
