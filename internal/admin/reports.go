package admin

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/pricing"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// The console's dashboards, usage and session pages (dev-docs/spec.md
// §3.8). A user's reads are scoped by the signed-in user's id only; the
// admin reads under /admin/api/admin/ take filters.

// Reports is what those pages read; controlplane's SQLiteProvider is one.
type Reports interface {
	AgentReady(ctx context.Context, agent string, now time.Time) (bool, error)
	SummarizeUsage(ctx context.Context, f controlplane.UsageFilter, byOwner bool) (controlplane.UsageSummary, error)
	UsageRecords(ctx context.Context, f controlplane.UsageFilter, max int) ([]controlplane.UsageRecord, int, error)
	ListSessions(ctx context.Context, f controlplane.SessionFilter) ([]controlplane.SessionRow, int, error)
	SessionOwner(ctx context.Context, id string) (string, error)
	CountUsers(ctx context.Context) (controlplane.Counts, error)
	RenameKey(ctx context.Context, userID, keyID, name string) error
}

// LiveSession is a session running in this server process.
type LiveSession struct {
	ID       string
	UserID   string
	Attached bool
}

// Live is the gateway's view of its running sessions.
type Live interface {
	Sessions() []LiveSession
	// Terminate stops a session for reason, controlplane.EndTerminated or
	// EndStopped. False: it doesn't run here.
	Terminate(id, reason string) bool
}

// SystemInfo is the read-only System page. Never put a secret in it.
type SystemInfo struct {
	Version     string    `json:"version"`
	StartedAt   time.Time `json:"started_at"`
	Listen      string    `json:"listen"`
	AdminListen string    `json:"admin_listen"`
	Sandbox     string    `json:"sandbox"`
	Agents      []string  `json:"agents"` // agents with a binary, sorted
	Database    string    `json:"database"`
	DataDir     string    `json:"data_dir"`
}

const (
	dashboardDays = 14
	maxCSVRows    = 10000
)

// queryInt reads an optional integer parameter in [lo, hi].
func queryInt(w http.ResponseWriter, r *http.Request, name string, def, lo, hi int) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s: want %d to %d", name, lo, hi))
		return 0, false
	}
	return n, true
}

// usageFilter reads days, agent, model and session_id, and with admin also user_id
// and account_id. A user's own reads are always pinned to userID.
func usageFilter(w http.ResponseWriter, r *http.Request, userID string, admin bool) (controlplane.UsageFilter, int, bool) {
	days, ok := queryInt(w, r, "days", 7, 1, proto.UsageMaxDays)
	if !ok {
		return controlplane.UsageFilter{}, 0, false
	}
	q := r.URL.Query()
	f := controlplane.UsageFilter{
		UserID: userID, Agent: q.Get("agent"), Model: q.Get("model"), SessionID: q.Get("session_id"),
		Since: controlplane.DayStart(time.Now()).AddDate(0, 0, -(days - 1)),
	}
	if admin {
		f.UserID, f.AccountID = q.Get("user_id"), q.Get("account_id")
	}
	return f, days, true
}

func zeroFilled(since time.Time, byDay map[string]proto.UsageTotals) []proto.UsageDay {
	today := controlplane.DayStart(time.Now())
	out := []proto.UsageDay{}
	for d := since; !d.After(today); d = d.AddDate(0, 0, 1) {
		k := d.Format("2006-01-02")
		out = append(out, proto.UsageDay{Date: k, UsageTotals: byDay[k]})
	}
	return out
}

func (s *Server) reports(w http.ResponseWriter) (Reports, bool) {
	rp, ok := s.store.(Reports)
	if !ok {
		writeErr(w, http.StatusNotFound, "this server keeps no usage data")
	}
	return rp, ok
}

func (s *Server) failed(w http.ResponseWriter, what string, err error) {
	log.Printf("portal: %s: %v", what, err)
	writeErr(w, http.StatusInternalServerError, "internal error")
}

// dashboard is the user's home: today, two weeks, their live sessions and
// which agents they can run now.
func (s *Server) dashboard(w http.ResponseWriter, r *http.Request, userID string) {
	rp, ok := s.reports(w)
	if !ok {
		return
	}
	ctx, now := r.Context(), time.Now()
	u, err := s.store.User(ctx, userID)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "sign in")
		return
	}
	today := controlplane.DayStart(now)
	since := today.AddDate(0, 0, -(dashboardDays - 1))
	sum, err := rp.SummarizeUsage(ctx, controlplane.UsageFilter{UserID: userID, Since: since}, false)
	if err != nil {
		s.failed(w, "dashboard", err)
		return
	}
	live, _, err := rp.ListSessions(ctx, controlplane.SessionFilter{UserID: userID, Status: "live", Limit: 20})
	if err != nil {
		s.failed(w, "dashboard", err)
		return
	}
	agents := []proto.AgentStatus{}
	for _, a := range s.Info.Agents {
		st := proto.AgentStatus{Name: a, Allowed: len(u.AllowedAgents) == 0 || slices.Contains(u.AllowedAgents, a)}
		if st.Allowed {
			if st.Ready, err = rp.AgentReady(ctx, a, now); err != nil {
				s.failed(w, "dashboard", err)
				return
			}
		}
		agents = append(agents, st)
	}
	writeJSON(w, map[string]any{
		"budget_usd": u.DailyBudgetUSD, "spent_today_usd": sum.ByDay[today.Format("2006-01-02")].CostUSD,
		"today": sum.ByDay[today.Format("2006-01-02")], "range": sum.Totals, "days": zeroFilled(since, sum.ByDay),
		"models": sum.Models, "agents": agents, "live_sessions": s.markAttached(live), "day_start": today.Unix(),
	})
}

func (s *Server) usage(admin bool) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, userID string) {
		rp, ok := s.reports(w)
		if !ok {
			return
		}
		f, _, ok := usageFilter(w, r, userID, admin)
		if !ok {
			return
		}
		sum, err := rp.SummarizeUsage(r.Context(), f, admin)
		if err != nil {
			s.failed(w, "usage", err)
			return
		}
		out := map[string]any{"since": f.Since.Unix(), "totals": sum.Totals, "days": zeroFilled(f.Since, sum.ByDay), "models": sum.Models}
		if admin {
			out["users"], out["accounts"] = sum.Users, sum.Accounts
			unpriced := []string{}
			for _, m := range sum.Models {
				if m.Model != "" && !pricing.Known(m.Model) && !slices.Contains(unpriced, m.Model) {
					unpriced = append(unpriced, m.Model)
				}
			}
			out["unpriced_models"] = unpriced
		}
		writeJSON(w, out)
	}
}

func (s *Server) usageRecords(admin bool) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, userID string) {
		rp, ok := s.reports(w)
		if !ok {
			return
		}
		f, _, ok := usageFilter(w, r, userID, admin)
		if !ok {
			return
		}
		csvOut := r.URL.Query().Get("format") == "csv"
		max := 200
		if csvOut {
			max = maxCSVRows
		}
		if f.Limit, ok = queryInt(w, r, "limit", 50, 1, max); !ok {
			return
		}
		if f.Offset, ok = queryInt(w, r, "offset", 0, 0, 1<<30); !ok {
			return
		}
		if csvOut {
			f.Limit, f.Offset = maxCSVRows, 0
		}
		recs, total, err := rp.UsageRecords(r.Context(), f, max)
		if err != nil {
			s.failed(w, "usage records", err)
			return
		}
		if csvOut {
			writeUsageCSV(w, recs, admin)
			return
		}
		if !admin {
			for i := range recs {
				recs[i].UserID, recs[i].UserName, recs[i].AccountID, recs[i].AccountName = "", "", "", ""
			}
		}
		writeJSON(w, map[string]any{"records": recs, "total": total})
	}
}

// csvCell keeps a spreadsheet from reading a cell as a formula.
func csvCell(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

// writeUsageCSV names the user and account of each turn only with owners
// (the admin export).
func writeUsageCSV(w http.ResponseWriter, recs []controlplane.UsageRecord, owners bool) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="sub2agent-usage-`+time.Now().UTC().Format("20060102-150405")+`.csv"`)
	cw := csv.NewWriter(w)
	row := func(at string, owner []string, rest ...string) {
		if !owners {
			owner = nil
		}
		_ = cw.Write(slices.Concat([]string{at}, owner, rest))
	}
	row("time_utc", []string{"user", "user_id", "account", "account_id"}, "agent", "model", "session_id",
		"input_tokens", "output_tokens", "cache_read", "cache_create", "cost_usd")
	for _, r := range recs {
		row(r.CreatedAt.Format(time.RFC3339), []string{csvCell(r.UserName), r.UserID, csvCell(r.AccountName), r.AccountID},
			csvCell(r.Agent), csvCell(r.Model), r.SessionID,
			strconv.FormatInt(r.InputTokens, 10), strconv.FormatInt(r.OutputTokens, 10),
			strconv.FormatInt(r.CacheRead, 10), strconv.FormatInt(r.CacheCreate, 10),
			strconv.FormatFloat(r.CostUSD, 'f', 6, 64))
	}
	cw.Flush()
}

// markAttached sets attached on live rows from the gateway, when the
// portal runs beside one.
func (s *Server) markAttached(rows []controlplane.SessionRow) []controlplane.SessionRow {
	if s.Live == nil {
		return rows
	}
	att := map[string]bool{}
	for _, l := range s.Live.Sessions() {
		att[l.ID] = l.Attached
	}
	for i := range rows {
		if rows[i].Status == "live" {
			a, ok := att[rows[i].ID]
			if ok {
				rows[i].Attached = &a
			}
		}
	}
	return rows
}

func (s *Server) sessionList(admin bool) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, userID string) {
		rp, ok := s.reports(w)
		if !ok {
			return
		}
		q := r.URL.Query()
		f := controlplane.SessionFilter{UserID: userID, Agent: q.Get("agent"), Status: q.Get("status"),
			Query: strings.TrimSpace(q.Get("q")), Owners: admin}
		if admin {
			f.UserID = q.Get("user_id")
		}
		if f.Status != "" && f.Status != "live" && f.Status != "ended" {
			writeErr(w, http.StatusBadRequest, "status is live or ended")
			return
		}
		if len(f.Query) > 200 {
			writeErr(w, http.StatusBadRequest, "q: at most 200 characters")
			return
		}
		days, ok := queryInt(w, r, "days", 0, 0, proto.UsageMaxDays)
		if !ok {
			return
		}
		if days > 0 { // absent or 0: from the start
			f.Since = controlplane.DayStart(time.Now()).AddDate(0, 0, -(days - 1))
		}
		if f.Limit, ok = queryInt(w, r, "limit", 50, 1, 200); !ok {
			return
		}
		if f.Offset, ok = queryInt(w, r, "offset", 0, 0, 1<<30); !ok {
			return
		}
		rows, total, err := rp.ListSessions(r.Context(), f)
		if err != nil {
			s.failed(w, "sessions", err)
			return
		}
		writeJSON(w, map[string]any{"sessions": s.sessionViews(rows, admin), "total": total})
	}
}

// sessionViews readies rows to show: the attached mark, and no account
// for anyone but an admin.
func (s *Server) sessionViews(rows []controlplane.SessionRow, admin bool) []controlplane.SessionRow {
	rows = s.markAttached(rows)
	if !admin {
		for i := range rows {
			rows[i].UserName, rows[i].AccountID, rows[i].AccountName = "", "", ""
		}
	}
	return rows
}

// sessionDetail is one session and what each model used in it. Another
// user's session is as unknown to a user as one that never was.
func (s *Server) sessionDetail(admin bool) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, userID string) {
		rp, ok := s.reports(w)
		if !ok {
			return
		}
		f := controlplane.SessionFilter{ID: r.PathValue("id"), Limit: 1}
		if !admin {
			f.UserID = userID
		}
		rows, _, err := rp.ListSessions(r.Context(), f)
		if err != nil {
			s.failed(w, "session", err)
			return
		}
		if len(rows) == 0 {
			writeErr(w, http.StatusNotFound, "no such session")
			return
		}
		sum, err := rp.SummarizeUsage(r.Context(), controlplane.UsageFilter{UserID: rows[0].UserID, SessionID: rows[0].ID}, false)
		if err != nil {
			s.failed(w, "session", err)
			return
		}
		writeJSON(w, map[string]any{"session": s.sessionViews(rows, admin)[0], "models": sum.Models})
	}
}

// stopSession lets a user stop a session of their own.
func (s *Server) stopSession(w http.ResponseWriter, r *http.Request, userID string) {
	rp, ok := s.reports(w)
	if !ok || !readJSON(w, r, &struct{}{}) {
		return
	}
	id := r.PathValue("id")
	owner, err := rp.SessionOwner(r.Context(), id)
	if err != nil && !errors.Is(err, controlplane.ErrSessionNotFound) {
		s.failed(w, "stop session", err)
		return
	}
	if err != nil || owner != userID || s.Live == nil || !s.Live.Terminate(id, controlplane.EndStopped) {
		writeErr(w, http.StatusNotFound, "no such live session")
		return
	}
	log.Printf("portal: user %s stopped their session %s", userID, id)
	writeJSON(w, map[string]any{})
}

func (s *Server) terminateSession(w http.ResponseWriter, r *http.Request, adminID string) {
	if !readJSON(w, r, &struct{}{}) {
		return
	}
	id := r.PathValue("id")
	if s.Live == nil || !s.Live.Terminate(id, controlplane.EndTerminated) {
		writeErr(w, http.StatusNotFound, "no such live session")
		return
	}
	log.Printf("admin: user %s terminated session %s", adminID, id)
	writeJSON(w, map[string]any{})
}

func (s *Server) renameKey(w http.ResponseWriter, r *http.Request, userID string) {
	rp, ok := s.reports(w)
	if !ok {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if len(name) > 64 {
		writeErr(w, http.StatusBadRequest, "a key's name is at most 64 characters")
		return
	}
	if !keyOK(w, rp.RenameKey(r.Context(), userID, r.PathValue("id"), name)) {
		return
	}
	writeJSON(w, map[string]any{})
}

// overview is the admin's home.
func (s *Server) overview(w http.ResponseWriter, r *http.Request, _ string) {
	rp, ok := s.reports(w)
	if !ok {
		return
	}
	ctx := r.Context()
	today := controlplane.DayStart(time.Now())
	since := today.AddDate(0, 0, -(dashboardDays - 1))
	counts, err := rp.CountUsers(ctx)
	if err != nil {
		s.failed(w, "overview", err)
		return
	}
	accs, err := s.store.ListAccounts(ctx)
	if err != nil {
		s.failed(w, "overview", err)
		return
	}
	type poolRow struct {
		Agent    string `json:"agent"`
		Total    int    `json:"total"`
		Ready    int    `json:"ready"`
		Cooling  int    `json:"cooling"`
		Disabled int    `json:"disabled"`
		InUse    int    `json:"in_use"`
		Capacity int    `json:"capacity"`
	}
	pool := map[string]*poolRow{}
	order := []string{}
	for _, a := range accs {
		p := pool[a.Agent]
		if p == nil {
			p = &poolRow{Agent: a.Agent}
			pool[a.Agent] = p
			order = append(order, a.Agent)
		}
		p.Total++
		p.InUse += a.ActiveLeases
		switch {
		case a.Status != "active":
			p.Disabled++
		case a.CooldownUntil.After(time.Now()):
			p.Cooling++
		default:
			p.Ready++
			p.Capacity += a.MaxConcurrency
		}
	}
	slices.Sort(order)
	pools := []poolRow{}
	for _, a := range order {
		pools = append(pools, *pool[a])
	}
	sum, err := rp.SummarizeUsage(ctx, controlplane.UsageFilter{Since: since}, false)
	if err != nil {
		s.failed(w, "overview", err)
		return
	}
	week, err := rp.SummarizeUsage(ctx, controlplane.UsageFilter{Since: today.AddDate(0, 0, -6)}, true)
	if err != nil {
		s.failed(w, "overview", err)
		return
	}
	_, liveCount, err := rp.ListSessions(ctx, controlplane.SessionFilter{Status: "live", Limit: 1})
	if err != nil {
		s.failed(w, "overview", err)
		return
	}
	attached := 0
	if s.Live != nil {
		for _, l := range s.Live.Sessions() {
			if l.Attached {
				attached++
			}
		}
	}
	top := func(n int) int { return min(n, 5) }
	writeJSON(w, map[string]any{
		"users": counts, "pools": pools, "live_sessions": liveCount, "attached_sessions": attached,
		"today": sum.ByDay[today.Format("2006-01-02")], "week": week.Totals, "days": zeroFilled(since, sum.ByDay),
		"top_users": week.Users[:top(len(week.Users))], "top_models": week.Models[:top(len(week.Models))],
	})
}

func (s *Server) system(w http.ResponseWriter, r *http.Request, _ string) {
	info := s.Info
	if info.Agents == nil {
		info.Agents = []string{}
	}
	writeJSON(w, map[string]any{"system": info, "uptime_seconds": int64(time.Since(info.StartedAt).Seconds()),
		"public_url": s.PublicURL, "downloads": s.Downloads != nil, "now": time.Now().UTC()})
}

func (s *Server) userKeys(w http.ResponseWriter, r *http.Request, _ string) {
	id := r.PathValue("id")
	if _, err := s.store.User(r.Context(), id); err != nil {
		userOK(w, controlplane.ErrUserNotFound)
		return
	}
	list, err := s.store.ListKeys(r.Context(), id)
	if err != nil {
		s.failed(w, "user keys", err)
		return
	}
	out := make([]keyView, 0, len(list))
	for _, k := range list {
		out = append(out, keyView{k.ID, k.Name, k.Prefix, k.CreatedAt, when(k.LastUsedAt), k.Revealable, k.Sync})
	}
	writeJSON(w, map[string]any{"keys": out})
}

func (s *Server) revokeUserKey(w http.ResponseWriter, r *http.Request, adminID string) {
	id, kid := r.PathValue("id"), r.PathValue("kid")
	err := s.store.RevokeKey(r.Context(), id, kid)
	if errors.Is(err, controlplane.ErrKeyNotFound) {
		writeErr(w, http.StatusNotFound, "no such key")
		return
	}
	if !keyOK(w, err) {
		return
	}
	log.Printf("admin: user %s revoked key %s of user %s", adminID, kid, id)
	writeJSON(w, map[string]any{})
}
