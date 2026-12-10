package launcher

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/yama-lei/sub2agent/internal/client"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

type agentInfo struct{ name, title string }

// agents are the CLIs sub2agentd drives (§10.1), in launcher order.
var agents = []agentInfo{
	{"claude", "Claude Code"},
	{"codex", "OpenAI Codex CLI"},
	{"gemini", "Gemini CLI"},
	{"opencode", "opencode"},
	{"pi", "pi coding agent"},
	{"agy", "Antigravity CLI"},
}

type tab int

const (
	tabLaunch tab = iota
	tabSettings
	tabUsage
	tabCount
)

var tabNames = [tabCount]string{"Launch", "Settings", "Usage"}

type editKind int

const (
	editModel editKind = iota
	editCwd
	editField
	editPassword
)

type editState struct {
	kind  editKind
	field int
	input textinput.Model
}

type healthMsg struct{ err error }

type loginMsg struct {
	key string
	err error
}

type model struct {
	opts *Options
	cfg  config.ClientConfig // effective: the file plus SUB2AGENT_SERVER/TOKEN
	file config.ClientConfig // what config.toml holds; Settings edits this

	tab       tab
	agent     int
	modelName string
	cwd       string
	mode      Mode

	fields []field
	row    int
	edit   *editState

	status    string
	statusErr bool
	health    string // "checking", "ok", or why not
	acct      account
	width     int

	choice *Choice // set when the user launches; nil when they quit
}

func newModel(opts *Options, last *lastRun, prev *Choice) (*model, error) {
	m := &model{opts: opts, fields: settingsFields(), mode: ModePTY, modelName: opts.Model, cwd: opts.Cwd, width: 80}
	if err := m.reload(); err != nil {
		return nil, err
	}
	m.agent = agentIndex(m.cfg.DefaultAgent)
	if prev != nil {
		m.agent, m.modelName, m.cwd, m.mode = agentIndex(prev.Agent), prev.Model, prev.Cwd, prev.Mode
	}
	if last != nil {
		m.status, m.statusErr = last.summary()
	}
	if strings.TrimSpace(m.cfg.Token) == "" {
		m.tab = tabSettings
		m.setStatus("No API key yet: set server and token below (or run the install command from your portal).", true)
	}
	return m, nil
}

func agentIndex(name string) int {
	for i, a := range agents {
		if a.name == name {
			return i
		}
	}
	return 0
}

// reload reads config.toml again: the file for Settings, and the
// effective config (environment applied) for launching.
func (m *model) reload() error {
	file, err := config.ReadClientFile(m.opts.ConfigPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadClient(m.opts.ConfigPath)
	if err != nil {
		return err
	}
	m.file, m.cfg = file, cfg
	return nil
}

func (m *model) setStatus(s string, isErr bool) { m.status, m.statusErr = s, isErr }

func (m *model) Init() tea.Cmd { return tea.Batch(m.healthCmd(), m.meCmd()) }

func (m *model) healthCmd() tea.Cmd {
	if strings.TrimSpace(m.cfg.Server) == "" {
		return nil
	}
	m.health = "checking"
	server, check := m.cfg.Server, m.opts.Health
	return func() tea.Msg { return healthMsg{err: check(context.Background(), server)} }
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 { // some terminals (and fresh ptys) report 0x0
			m.width = msg.Width
		}
		return m, nil
	case healthMsg:
		if msg.err != nil {
			m.health = firstLine(msg.err.Error())
		} else {
			m.health = "ok"
		}
		return m, nil
	case meMsg, usageMsg, quotaMsg:
		m.acct.update(msg)
		return m, nil
	case loginMsg:
		if msg.err != nil {
			m.setStatus("sign-in failed: "+firstLine(msg.err.Error()), true)
			return m, nil
		}
		m.saveField(m.fieldIndex(kindLogin), msg.key, "transcript key saved: sessions now sync with the server")
		return m, nil
	case tea.KeyMsg:
		if m.edit != nil {
			return m.updateEdit(msg)
		}
		return m.updateKey(msg)
	}
	return m, nil
}

func (m *model) fieldIndex(k fieldKind) int {
	for i, f := range m.fields {
		if f.kind == k {
			return i
		}
	}
	return -1
}

func (m *model) updateKey(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "ctrl+c", "q", "esc":
		return m, tea.Quit
	case "tab":
		m.tab = (m.tab + 1) % tabCount
		return m, m.openUsage()
	case "shift+tab":
		m.tab = (m.tab + tabCount - 1) % tabCount
		return m, m.openUsage()
	case "1":
		m.tab = tabLaunch
		return m, nil
	case "2":
		m.tab = tabSettings
		return m, nil
	case "3":
		m.tab = tabUsage
		return m, m.openUsage()
	}
	switch m.tab {
	case tabLaunch:
		return m.updateLaunch(k)
	case tabUsage:
		return m.updateUsage(k)
	}
	return m.updateSettings(k)
}

func (m *model) acpcOK() bool {
	return m.opts.ACPC != "" && containsStr(client.ACPCAgents, agents[m.agent].name)
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (m *model) updateLaunch(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "up", "k":
		m.agent = (m.agent + len(agents) - 1) % len(agents)
	case "down", "j":
		m.agent = (m.agent + 1) % len(agents)
	case "a", " ", "left", "right":
		if m.mode == ModeACPC {
			m.mode = ModePTY
		} else if m.acpcOK() {
			m.mode = ModeACPC
		} else if m.opts.ACPC == "" {
			m.setStatus("acpc is not installed (optional): see `sub acpc --help`", true)
		} else {
			m.setStatus("acpc mode is for "+strings.Join(client.ACPCAgents, " and "), true)
		}
	case "m":
		m.startEdit(editModel, -1, m.modelName, "model (empty: the agent's default)")
	case "d":
		m.startEdit(editCwd, -1, m.cwd, "working directory")
	case "enter":
		return m.launch()
	}
	return m, nil
}

func (m *model) launch() (tea.Model, tea.Cmd) {
	if strings.TrimSpace(m.cfg.Token) == "" {
		m.tab = tabSettings
		m.setStatus("set an API key first", true)
		return m, nil
	}
	c := Choice{Agent: agents[m.agent].name, Model: m.modelName, Cwd: m.cwd, Mode: m.mode}
	if c.Mode == ModeACPC && !m.acpcOK() {
		c.Mode = ModePTY
	}
	if st, err := os.Stat(c.Cwd); err != nil || !st.IsDir() {
		m.setStatus(fmt.Sprintf("working directory %s is not a directory", c.Cwd), true)
		return m, nil
	}
	m.choice = &c
	return m, tea.Quit
}

func (m *model) updateSettings(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	f := m.fields[m.row]
	switch k.String() {
	case "up", "k":
		m.row = (m.row + len(m.fields) - 1) % len(m.fields)
	case "down", "j":
		m.row = (m.row + 1) % len(m.fields)
	case "left", "h":
		if f.kind == kindChoice {
			m.cycle(-1)
		}
	case "right", "l":
		if f.kind == kindChoice {
			m.cycle(1)
		}
	case "x":
		if f.kind == kindLogin && m.file.Transcript.Key != "" {
			m.saveField(m.row, "", "transcript key removed: cloud sync is off")
		}
	case "enter", " ":
		switch f.kind {
		case kindBool:
			v := "true"
			if f.get(&m.file) == "true" {
				v = "false"
			}
			m.saveField(m.row, v, "")
		case kindChoice:
			m.cycle(1)
		case kindText, kindList:
			m.startEdit(editField, m.row, f.get(&m.file), f.label)
		case kindSecret:
			m.startEdit(editField, m.row, "", f.label+" (paste the new value)")
			m.edit.input.EchoMode = textinput.EchoPassword
		case kindLogin:
			if strings.TrimSpace(m.cfg.Token) == "" {
				m.setStatus("set an API key first", true)
				break
			}
			m.startEdit(editPassword, m.row, "", "portal password")
			m.edit.input.EchoMode = textinput.EchoPassword
		}
	}
	return m, nil
}

func (m *model) cycle(dir int) {
	f := m.fields[m.row]
	cur := f.get(&m.file)
	i := 0
	for j, c := range f.choices {
		if c == cur {
			i = j
		}
	}
	i = (i + dir + len(f.choices)) % len(f.choices)
	m.saveField(m.row, f.choices[i], "")
}

// saveField checks v on a copy of the file config, then writes it through
// config.UpdateClient, which checks again. Any refusal leaves the file as
// it was and shows why.
func (m *model) saveField(i int, v, done string) {
	f := m.fields[i]
	c := m.file
	err := f.set(&c, v)
	if err == nil {
		err = config.ValidateClient(c)
	}
	if err == nil {
		err = config.UpdateClient(m.opts.ConfigPath, func(x *config.ClientConfig) { _ = f.set(x, v) })
	}
	if err == nil {
		err = m.reload()
	}
	if err != nil {
		m.setStatus("not saved: "+firstLine(err.Error()), true)
		return
	}
	if done == "" {
		shown := f.get(&m.file)
		if f.kind == kindSecret {
			shown = maskSecret(shown)
		}
		done = fmt.Sprintf("saved %s = %s", f.label, shown)
	}
	if f.env != "" && os.Getenv(f.env) != "" {
		done += fmt.Sprintf(" (but %s overrides it)", f.env)
	}
	m.setStatus(done, false)
}

func (m *model) startEdit(kind editKind, field int, value, prompt string) {
	in := textinput.New()
	in.Prompt = prompt + ": "
	in.SetValue(value)
	in.CursorEnd()
	in.Focus()
	m.edit = &editState{kind: kind, field: field, input: in}
}

func (m *model) updateEdit(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.edit = nil
		return m, nil
	case "enter":
		e := m.edit
		m.edit = nil
		return m, m.commitEdit(e)
	}
	var cmd tea.Cmd
	m.edit.input, cmd = m.edit.input.Update(k)
	return m, cmd
}

func (m *model) commitEdit(e *editState) tea.Cmd {
	v := e.input.Value()
	switch e.kind {
	case editModel:
		v = strings.TrimSpace(v)
		if v != "" {
			if err := proto.ValidModel(v); err != nil {
				m.setStatus(err.Error(), true)
				return nil
			}
		}
		m.modelName = v
	case editCwd:
		dir, err := expandDir(v)
		if err != nil {
			m.setStatus(err.Error(), true)
			return nil
		}
		m.cwd = dir
	case editField:
		m.saveField(e.field, v, "")
		if k := m.fields[e.field]; k.env == "SUB2AGENT_SERVER" || k.env == "SUB2AGENT_TOKEN" {
			// server or key changed: check the new one, and forget the old account
			m.resetAccount()
			return tea.Batch(m.healthCmd(), m.meCmd())
		}
	case editPassword:
		if v == "" {
			return nil
		}
		m.setStatus("signing in…", false)
		server, token, login := m.cfg.Server, m.cfg.Token, m.opts.Login
		return func() tea.Msg {
			key, err := login(context.Background(), server, token, v)
			return loginMsg{key: key, err: err}
		}
	}
	return nil
}

// expandDir resolves ~ and relative paths and insists on a directory.
func expandDir(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "~" || strings.HasPrefix(v, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		v = filepath.Join(home, strings.TrimPrefix(v, "~"))
	}
	abs, err := filepath.Abs(v)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("working directory: %w", err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("working directory %s is not a directory", abs)
	}
	return abs, nil
}

// ---- view ----

var (
	colAccent = lipgloss.AdaptiveColor{Light: "#5b4bd6", Dark: "#9d8cff"}
	colDim    = lipgloss.AdaptiveColor{Light: "#7a7a85", Dark: "#8a8a96"}
	colOK     = lipgloss.AdaptiveColor{Light: "#1d8a4e", Dark: "#4ccf86"}
	colErr    = lipgloss.AdaptiveColor{Light: "#c4352b", Dark: "#ff6b61"}

	stBrand    = lipgloss.NewStyle().Bold(true).Foreground(colAccent)
	stDim      = lipgloss.NewStyle().Foreground(colDim)
	stOK       = lipgloss.NewStyle().Foreground(colOK)
	stErr      = lipgloss.NewStyle().Foreground(colErr)
	stSel      = lipgloss.NewStyle().Bold(true).Foreground(colAccent)
	stTabOn    = lipgloss.NewStyle().Bold(true).Foreground(colAccent).Underline(true)
	stTabOff   = lipgloss.NewStyle().Foreground(colDim)
	stSection  = lipgloss.NewStyle().Bold(true)
	stFrame    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colDim).Padding(0, 1)
	stBold     = lipgloss.NewStyle().Bold(true)
	stModeOn   = lipgloss.NewStyle().Bold(true).Foreground(colAccent).Reverse(true).Padding(0, 1)
	stModeOff  = lipgloss.NewStyle().Foreground(colDim).Padding(0, 1)
	labelWidth = 20
)

func (m *model) View() string {
	w := m.width - 2
	if w > 96 {
		w = 96
	}
	if w < 40 {
		w = 40
	}
	inner := w - 4

	var b strings.Builder
	b.WriteString(m.header(inner))
	b.WriteString("\n")
	for t := tab(0); t < tabCount; t++ {
		name := fmt.Sprintf("%d %s", t+1, tabNames[t])
		if t == m.tab {
			b.WriteString(stTabOn.Render(name))
		} else {
			b.WriteString(stTabOff.Render(name))
		}
		b.WriteString("   ")
	}
	b.WriteString("\n\n")
	switch m.tab {
	case tabLaunch:
		b.WriteString(m.viewLaunch())
	case tabUsage:
		b.WriteString(m.viewUsage(inner))
	default:
		b.WriteString(m.viewSettings())
	}
	b.WriteString("\n")
	b.WriteString(stDim.Render(strings.Repeat("─", inner)))
	b.WriteString("\n")
	if m.edit != nil {
		b.WriteString(m.edit.input.View())
		b.WriteString("\n")
		b.WriteString(stDim.Render("enter save · esc cancel"))
	} else {
		if m.status != "" {
			st := stOK
			if m.statusErr {
				st = stErr
			}
			b.WriteString(st.Render(truncate(m.status, inner)))
			b.WriteString("\n")
		}
		b.WriteString(stDim.Render(m.help()))
	}
	return stFrame.Width(w).Render(b.String())
}

func (m *model) header(inner int) string {
	left := stBrand.Render("sub2agent")
	var parts []string
	if host := serverHost(m.cfg.Server); host != "" {
		parts = append(parts, host)
		switch m.health {
		case "ok":
			parts = append(parts, stOK.Render("● online"))
		case "checking", "":
			parts = append(parts, stDim.Render("○ checking"))
		default:
			parts = append(parts, stErr.Render("✗ "+truncate(m.health, 32)))
		}
	} else {
		parts = append(parts, stErr.Render("no server"))
	}
	if strings.TrimSpace(m.cfg.Token) == "" {
		parts = append(parts, stErr.Render("no key"))
	} else {
		parts = append(parts, stDim.Render("key "+maskSecret(m.cfg.Token)))
	}
	right := strings.Join(parts, stDim.Render(" · "))
	gap := inner - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	return left + strings.Repeat(" ", gap) + right
}

func (m *model) viewLaunch() string {
	var b strings.Builder
	for i, a := range agents {
		cursor, st := "  ", lipgloss.NewStyle()
		if i == m.agent {
			cursor, st = stSel.Render("► "), stSel
		}
		line := cursor + st.Render(fmt.Sprintf("%-10s", a.name)) + stDim.Render(a.title)
		if a.name == m.file.DefaultAgent {
			line += stDim.Render("  (default)")
		}
		line += m.acct.agentMark(a.name)
		b.WriteString(line + "\n")
	}
	b.WriteString("\n")
	modelShown := m.modelName
	if modelShown == "" {
		modelShown = stDim.Render("agent default")
	}
	b.WriteString(stDim.Render(fmt.Sprintf("%-7s", "model")) + modelShown + "\n")
	b.WriteString(stDim.Render(fmt.Sprintf("%-7s", "dir")) + tildePath(m.cwd) + "\n")
	pty, acpc := stModeOff, stModeOff
	if m.mode == ModeACPC {
		acpc = stModeOn
	} else {
		pty = stModeOn
	}
	modes := pty.Render("pty") + " " + acpc.Render("acpc")
	if !m.acpcOK() {
		modes = pty.Render("pty") + " " + stDim.Render("acpc n/a")
	}
	b.WriteString(stDim.Render(fmt.Sprintf("%-7s", "mode")) + modes + "\n")
	return b.String()
}

func (m *model) viewSettings() string {
	var b strings.Builder
	section := ""
	for i, f := range m.fields {
		if f.section != section {
			if section != "" {
				b.WriteString("\n")
			}
			section = f.section
			b.WriteString(stSection.Render(section) + "\n")
		}
		cursor, lst := "  ", lipgloss.NewStyle()
		if i == m.row {
			cursor, lst = stSel.Render("► "), stSel
		}
		val := f.get(&m.file)
		switch f.kind {
		case kindSecret:
			val = maskSecret(val)
		case kindBool:
			if val == "true" {
				val = stOK.Render("on")
			} else {
				val = stDim.Render("off")
			}
		case kindChoice:
			val = "‹ " + stBold.Render(val) + " ›"
		case kindList, kindText:
			if val == "" {
				val = stDim.Render("(empty)")
			}
		case kindLogin:
			if val == "on" {
				val = stOK.Render("on")
			} else {
				val = stDim.Render("off")
			}
		}
		line := cursor + lst.Render(fmt.Sprintf("%-*s", labelWidth, f.label)) + val
		if f.env != "" && os.Getenv(f.env) != "" {
			line += stErr.Render("  (" + f.env + " overrides)")
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("\n" + stDim.Render(m.fields[m.row].help) + "\n")
	b.WriteString(stDim.Render("file: "+tildePath(m.opts.ConfigPath)) + "\n")
	return b.String()
}

func (m *model) help() string {
	switch m.tab {
	case tabLaunch:
		return "↑↓ agent · enter launch · m model · d dir · a mode · tab next · q quit"
	case tabUsage:
		if m.acct.me != nil && m.acct.me.Admin {
			return "←→ range · r refresh · u read quotas now · tab next · q quit"
		}
		return "←→ range · r refresh · tab next · q quit"
	}
	switch m.fields[m.row].kind {
	case kindChoice:
		return "↑↓ move · ←→ change · tab next · q quit"
	case kindBool:
		return "↑↓ move · enter toggle · tab next · q quit"
	case kindLogin:
		return "↑↓ move · enter sign in · x turn off · tab next · q quit"
	}
	return "↑↓ move · enter edit · tab next · q quit"
}

func tildePath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if p == home {
			return "~"
		}
		if strings.HasPrefix(p, home+string(filepath.Separator)) {
			return "~" + p[len(home):]
		}
	}
	return p
}

func truncate(s string, n int) string {
	r := []rune(s)
	if n > 1 && len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
