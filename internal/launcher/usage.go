package launcher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/yama-lei/sub2agent/internal/client"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// usageRanges are the day ranges ←→ steps through on the Usage tab.
var usageRanges = []int{7, 30, 90}

// account is what the server says about the key (§3.6 phase 2). It only
// decorates the launcher: none of it gates launching, the server does.
type account struct {
	gen int // bumped when server or key change, so late answers are dropped

	me    *proto.MeResponse
	meErr error

	usage        *proto.UsageResponse
	usageErr     error
	usageLoading bool
	rangeIdx     int

	quota        *proto.QuotaResponse
	quotaErr     error
	quotaLoading bool
	quotaReading bool // an admin's read-now in flight
}

type quotaMsg struct {
	gen  int
	q    *proto.QuotaResponse
	err  error
	read bool // answer to a read-now
}

type meMsg struct {
	gen int
	me  *proto.MeResponse
	err error
}

type usageMsg struct {
	gen int
	u   *proto.UsageResponse
	err error
}

func (a *account) update(msg tea.Msg) {
	switch msg := msg.(type) {
	case meMsg:
		if msg.gen == a.gen {
			a.me, a.meErr = msg.me, msg.err
		}
	case usageMsg:
		if msg.gen == a.gen {
			a.usage, a.usageErr, a.usageLoading = msg.u, msg.err, false
		}
	case quotaMsg:
		if msg.gen == a.gen {
			if msg.q != nil || !msg.read {
				a.quota = msg.q
			}
			a.quotaErr, a.quotaLoading = msg.err, false
			if msg.read {
				a.quotaReading = false
			}
		}
	}
}

func (m *model) hasKey() bool {
	return strings.TrimSpace(m.cfg.Server) != "" && strings.TrimSpace(m.cfg.Token) != ""
}

// resetAccount forgets what the old server or key said.
func (m *model) resetAccount() { m.acct = account{gen: m.acct.gen + 1, rangeIdx: m.acct.rangeIdx} }

func (m *model) meCmd() tea.Cmd {
	if !m.hasKey() {
		return nil
	}
	gen, server, token, fetch := m.acct.gen, m.cfg.Server, m.cfg.Token, m.opts.Me
	return func() tea.Msg {
		me, err := fetch(context.Background(), server, token)
		return meMsg{gen: gen, me: me, err: err}
	}
}

func (m *model) usageCmd() tea.Cmd {
	if !m.hasKey() {
		return nil
	}
	m.acct.usageLoading = true
	gen, server, token, fetch, days := m.acct.gen, m.cfg.Server, m.cfg.Token, m.opts.Usage, usageRanges[m.acct.rangeIdx]
	return func() tea.Msg {
		u, err := fetch(context.Background(), server, token, days)
		return usageMsg{gen: gen, u: u, err: err}
	}
}

func (m *model) quotaCmd() tea.Cmd {
	if !m.hasKey() {
		return nil
	}
	m.acct.quotaLoading = true
	gen, server, token, fetch := m.acct.gen, m.cfg.Server, m.cfg.Token, m.opts.Quota
	return func() tea.Msg {
		q, err := fetch(context.Background(), server, token)
		return quotaMsg{gen: gen, q: q, err: err}
	}
}

// readQuotaCmd has the server read every account's quota now (admin).
func (m *model) readQuotaCmd() tea.Cmd {
	if !m.hasKey() || m.acct.quotaReading || m.acct.me == nil || !m.acct.me.Admin {
		return nil
	}
	m.acct.quotaReading = true
	gen, server, token, read := m.acct.gen, m.cfg.Server, m.cfg.Token, m.opts.RefreshQuota
	return func() tea.Msg {
		q, err := read(context.Background(), server, token, proto.QuotaRefreshRequest{})
		return quotaMsg{gen: gen, q: q, err: err, read: true}
	}
}

// openUsage loads the Usage tab the first time it is shown.
func (m *model) openUsage() tea.Cmd {
	if m.tab != tabUsage || m.acct.usage != nil || m.acct.usageLoading {
		return nil
	}
	return tea.Batch(m.usageCmd(), m.meCmd(), m.quotaCmd())
}

func (m *model) updateUsage(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "r":
		return m, tea.Batch(m.usageCmd(), m.meCmd(), m.quotaCmd())
	case "u":
		return m, m.readQuotaCmd()
	case "left", "h":
		m.acct.rangeIdx = (m.acct.rangeIdx + len(usageRanges) - 1) % len(usageRanges)
		return m, m.usageCmd()
	case "right", "l":
		m.acct.rangeIdx = (m.acct.rangeIdx + 1) % len(usageRanges)
		return m, m.usageCmd()
	}
	return m, nil
}

// agentMark is the note beside an agent on the Launch tab.
func (a *account) agentMark(name string) string {
	if a.me == nil {
		return ""
	}
	for _, s := range a.me.Agents {
		if s.Name != name {
			continue
		}
		switch {
		case !s.Allowed:
			return stErr.Render("  ✗ not allowed")
		case !s.Ready:
			return stDim.Render("  ○ no account ready")
		}
		return ""
	}
	return stDim.Render("  ✗ not on this server")
}

func (m *model) viewUsage(inner int) string {
	a := &m.acct
	var b strings.Builder
	if !m.hasKey() {
		return stDim.Render("Set the server and API key on the Settings tab to see usage.") + "\n"
	}

	// today against the budget
	switch {
	case a.me != nil:
		me := a.me
		who := stBold.Render(me.User)
		if me.Admin {
			who += stDim.Render(" (admin)")
		}
		b.WriteString(stDim.Render(fmt.Sprintf("%-7s", "user")) + who + "\n")
		line := stDim.Render(fmt.Sprintf("%-7s", "today")) + money(me.SpentTodayUSD)
		if me.DailyBudgetUSD > 0 {
			frac := me.SpentTodayUSD / me.DailyBudgetUSD
			st := stOK
			if frac >= 0.9 {
				st = stErr
			}
			line += stDim.Render(" of "+money(me.DailyBudgetUSD)) + "  " +
				st.Render(bar(frac, 20)) + stDim.Render(fmt.Sprintf(" %3.0f%%", 100*min(frac, 9.99)))
		} else {
			line += stDim.Render("  (no daily limit)")
		}
		b.WriteString(line + "\n")
		b.WriteString(stDim.Render(fmt.Sprintf("%-7s", "")+"the budget resets at 00:00 UTC") + "\n\n")
	case a.meErr != nil:
		b.WriteString(stErr.Render(accountErr(a.meErr)) + "\n\n")
	}

	b.WriteString(a.viewQuota(time.Now()))

	days := usageRanges[a.rangeIdx]
	title := fmt.Sprintf("Last %d days", days)
	if a.usageLoading {
		title += stDim.Render("  loading…")
	}
	b.WriteString(stSection.Render(title) + "\n")
	u := a.usage
	if u == nil {
		if a.usageErr != nil {
			b.WriteString(stErr.Render(accountErr(a.usageErr)) + "\n")
		} else if !a.usageLoading {
			b.WriteString(stDim.Render("press r to load") + "\n")
		}
		return b.String()
	}

	// per day, or per week for longer ranges, so the tab stays short
	type row struct {
		label string
		t     proto.UsageTotals
	}
	var rows []row
	step := 1
	if len(u.Days) > 14 {
		step = 7
	}
	// whole buckets back from today; the oldest may be short
	for end := len(u.Days); end > 0; end -= step {
		start := max(0, end-step)
		r := row{label: u.Days[start].Date[5:]}
		if step > 1 {
			r.label = "wk " + r.label
		}
		for _, d := range u.Days[start:end] {
			addTotals(&r.t, d.UsageTotals)
		}
		rows = append([]row{r}, rows...)
	}
	var total proto.UsageTotals
	maxCost := 0.0
	for _, r := range rows {
		addTotals(&total, r.t)
		maxCost = max(maxCost, r.t.CostUSD)
	}
	barW := max(inner-40, 8)
	for _, r := range rows {
		frac := 0.0
		if maxCost > 0 {
			frac = r.t.CostUSD / maxCost
		}
		b.WriteString(fmt.Sprintf("%-9s", r.label) + stSel.Render(fmt.Sprintf("%-*s", barW, strings.TrimRight(bar(frac, barW), "░"))) +
			fmt.Sprintf(" %9s", money(r.t.CostUSD)) + stDim.Render(fmt.Sprintf(" %5d turns", r.t.Turns)) + "\n")
	}
	b.WriteString(stDim.Render(fmt.Sprintf("%-9s", "total")) + stBold.Render(money(total.CostUSD)) +
		stDim.Render(fmt.Sprintf(" · %d turns · %s in · %s out · %s cached", total.Turns,
			tokens(total.InputTokens), tokens(total.OutputTokens), tokens(total.CacheRead))) + "\n")

	if len(u.Models) > 0 {
		b.WriteString("\n" + stSection.Render("By model") + "\n")
		b.WriteString(stDim.Render(fmt.Sprintf("%-28s %6s %8s %8s %9s", "agent / model", "turns", "in", "out", "cost")) + "\n")
		for i, md := range u.Models {
			if i == 6 {
				b.WriteString(stDim.Render(fmt.Sprintf("… %d more", len(u.Models)-6)) + "\n")
				break
			}
			name := md.Agent + " / " + md.Model
			if md.Model == "" {
				name = md.Agent + " / (default)"
			}
			b.WriteString(fmt.Sprintf("%-28s %6d %8s %8s %9s", truncate(name, 28), md.Turns,
				tokens(md.InputTokens), tokens(md.OutputTokens), money(md.CostUSD)) + "\n")
		}
	}
	return b.String()
}

// viewQuota is the accounts' last quota readings: each window's use and
// when it resets. Nothing from a server that keeps no quota.
func (a *account) viewQuota(now time.Time) string {
	if errors.Is(a.quotaErr, client.ErrNoAccountData) || (a.quota == nil && a.quotaErr == nil && !a.quotaReading) {
		return ""
	}
	var b strings.Builder
	title := "Account quota"
	if a.quotaReading {
		title += stDim.Render("  reading with each agent's CLI…")
	}
	b.WriteString(stSection.Render(title) + "\n")
	if a.quotaErr != nil {
		b.WriteString(stErr.Render("quota unavailable: "+firstLine(a.quotaErr.Error())) + "\n")
	}
	if a.quota != nil && len(a.quota.Accounts) == 0 {
		b.WriteString(stDim.Render("no account of your agents") + "\n")
	}
	if a.quota != nil {
		for _, q := range a.quota.Accounts {
			head := stBold.Render(q.Agent) + " " + q.Account
			switch {
			case q.ReadAt == 0 && q.Error == "":
				head += stDim.Render("  not read yet")
			case q.ReadAt > 0:
				head += stDim.Render("  read " + ago(now, q.ReadAt))
			}
			b.WriteString(head + "\n")
			if q.Error != "" && q.TriedAt >= q.ReadAt {
				b.WriteString("  " + stErr.Render(truncate(firstLine(q.Error), 70)) + "\n")
			}
			for _, w := range q.Windows {
				name := w.Name
				if w.Group != "" {
					name = shortGroup(w.Group) + " " + name
				}
				st := stOK
				if w.UsedPercent >= 90 {
					st = stErr
				}
				line := "  " + fmt.Sprintf("%-14s", truncate(name, 14)) + st.Render(bar(w.UsedPercent/100, 16)) +
					fmt.Sprintf(" %3.0f%%", w.UsedPercent)
				if w.ResetsAt > now.Unix() {
					line += stDim.Render("  resets in " + span(time.Unix(w.ResetsAt, 0).Sub(now)))
				}
				b.WriteString(line + "\n")
			}
		}
	}
	return b.String() + "\n"
}

// shortGroup names an agy model group in a word.
func shortGroup(g string) string {
	switch g {
	case "Gemini Models":
		return "gemini"
	case "Claude and GPT models":
		return "claude/gpt"
	}
	return strings.ToLower(strings.Fields(g + " ?")[0])
}

func ago(now time.Time, unix int64) string {
	d := now.Sub(time.Unix(unix, 0))
	if d < time.Minute {
		return "just now"
	}
	return span(d) + " ago"
}

// span is d as 3d4h, 2h05m or 7m.
func span(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	switch {
	case m >= 24*60:
		return fmt.Sprintf("%dd%dh", m/(24*60), m%(24*60)/60)
	case m >= 60:
		return fmt.Sprintf("%dh%02dm", m/60, m%60)
	}
	return fmt.Sprintf("%dm", max(m, 1))
}

func accountErr(err error) string {
	if errors.Is(err, client.ErrNoAccountData) {
		return "this server does not report usage (upgrade sub2agentd)"
	}
	return "usage unavailable: " + firstLine(err.Error())
}

func addTotals(dst *proto.UsageTotals, t proto.UsageTotals) {
	dst.Turns += t.Turns
	dst.InputTokens += t.InputTokens
	dst.OutputTokens += t.OutputTokens
	dst.CacheRead += t.CacheRead
	dst.CacheCreate += t.CacheCreate
	dst.CostUSD += t.CostUSD
}

// bar is frac (0..1, clamped) of width w as █ on ░.
func bar(frac float64, w int) string {
	n := int(frac*float64(w) + 0.5)
	n = max(0, min(n, w))
	if frac > 0 && n == 0 {
		n = 1 // anything spent shows
	}
	return strings.Repeat("█", n) + strings.Repeat("░", w-n)
}

func money(v float64) string {
	if v >= 100 {
		return fmt.Sprintf("$%.0f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprintf("%d", n)
}
