// Package launcher is the terminal UI a bare `sub` (or `sub ui`) opens: an
// agent launcher and a settings screen over the client config.toml
// (dev-docs/spec.md §3.6). It runs no session itself: Enter quits the UI
// program and the same process runs the session on the same terminal, then
// reopens the launcher.
package launcher

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/yama-lei/sub2agent/internal/client"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// Mode is how a launched session is shown.
type Mode string

const (
	// ModePTY runs the agent's own TUI over the remote PTY (client.Run).
	ModePTY Mode = "pty"
	// ModeACPC runs the acpc terminal UI on `sub acp <agent>` (client.RunACPC).
	ModeACPC Mode = "acpc"
)

// Choice is what the user picked on the Launch tab.
type Choice struct {
	Agent string
	Model string
	Cwd   string
	Mode  Mode
}

// LaunchFunc runs one session on the terminal and returns its exit code.
// Session notices go to notices, so the launcher can show them.
type LaunchFunc func(ctx context.Context, cfg config.ClientConfig, c Choice, notices io.Writer) (int, error)

// LoginFunc trades the portal password for the transcript key (§7.2).
type LoginFunc func(ctx context.Context, server, token, password string) (string, error)

// HealthFunc reports whether the configured server answers.
type HealthFunc func(ctx context.Context, server string) error

// MeFunc reads GET /v1/me; UsageFunc reads GET /v1/usage?days=N (§3.6).
type MeFunc func(ctx context.Context, server, token string) (*proto.MeResponse, error)
type UsageFunc func(ctx context.Context, server, token string, days int) (*proto.UsageResponse, error)

// QuotaFunc reads GET /v1/quota; RefreshQuotaFunc asks POST
// /v1/quota/refresh (admin) to read every account's quota now.
type QuotaFunc func(ctx context.Context, server, token string) (*proto.QuotaResponse, error)
type RefreshQuotaFunc func(ctx context.Context, server, token string, req proto.QuotaRefreshRequest) (*proto.QuotaResponse, error)

// Options parameterizes Run. Zero values select the real behavior.
type Options struct {
	ConfigPath string
	// Model and Cwd prefill the Launch tab (from --model / --cwd).
	Model string
	Cwd   string
	// In and Out are the terminal; nil: stdin and stdout.
	In  io.Reader
	Out io.Writer
	// Notices gets the last session's notices when the launcher quits; nil: stderr.
	Notices io.Writer

	Launch LaunchFunc
	Login  LoginFunc
	Health HealthFunc
	Me     MeFunc
	Usage  UsageFunc
	Quota  QuotaFunc
	// RefreshQuota is u on the Usage tab, for an admin key.
	RefreshQuota RefreshQuotaFunc
	// ACPC is the acpc executable; "" looks it up, and none found leaves
	// acpc mode unavailable.
	ACPC string
}

// lastRun is the outcome of the previous session, shown in the status line.
type lastRun struct {
	choice  Choice
	code    int
	err     error
	notices string
}

// Run shows the launcher until the user quits, running each session the
// user launches in between. The config is read again every time the
// launcher opens, so settings changed in a session take effect.
func Run(ctx context.Context, opts Options) (int, error) {
	if opts.In == nil {
		opts.In = os.Stdin
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Notices == nil {
		opts.Notices = os.Stderr
	}
	if opts.Launch == nil {
		opts.Launch = realLaunch(opts)
	}
	if opts.Login == nil {
		opts.Login = client.FetchTranscriptKey
	}
	if opts.Health == nil {
		opts.Health = checkHealth
	}
	if opts.Me == nil {
		opts.Me = client.FetchMe
	}
	if opts.Usage == nil {
		opts.Usage = client.FetchUsage
	}
	if opts.Quota == nil {
		opts.Quota = client.FetchQuota
	}
	if opts.RefreshQuota == nil {
		opts.RefreshQuota = client.RefreshQuota
	}
	if opts.Cwd == "" {
		opts.Cwd, _ = os.Getwd()
	}
	if opts.ACPC == "" {
		if self, err := os.Executable(); err == nil {
			opts.ACPC, _ = client.FindACPC(self)
		}
	}

	var last *lastRun
	var prev *Choice
	for {
		m, err := newModel(&opts, last, prev)
		if err != nil {
			return 1, err
		}
		p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithInput(opts.In), tea.WithOutput(opts.Out), tea.WithContext(ctx))
		res, err := p.Run()
		if err != nil {
			return 1, fmt.Errorf("launcher: %w", err)
		}
		fm := res.(*model)
		if fm.choice == nil {
			if last != nil && last.notices != "" {
				_, _ = io.WriteString(opts.Notices, last.notices)
			}
			return 0, nil
		}
		c := *fm.choice
		var notes bytes.Buffer
		code, err := opts.Launch(ctx, fm.cfg, c, &notes)
		last = &lastRun{choice: c, code: code, err: err, notices: notes.String()}
		prev = &c
		if ctx.Err() != nil {
			return code, ctx.Err()
		}
	}
}

// realLaunch runs the session the way `sub <agent>` and `sub acpc <agent>` do.
func realLaunch(opts Options) LaunchFunc {
	return func(ctx context.Context, cfg config.ClientConfig, c Choice, notices io.Writer) (int, error) {
		if c.Mode == ModeACPC {
			return client.RunACPC(cfg, client.ACPCOptions{
				Agent: c.Agent, Model: c.Model, Cwd: c.Cwd, Binary: opts.ACPC, ConfigPath: opts.ConfigPath,
			})
		}
		return client.Run(ctx, cfg, client.RunOptions{
			Agent: c.Agent, Model: c.Model, Cwd: c.Cwd,
			In: opts.In, Out: opts.Out, Notices: notices, ConfigPath: opts.ConfigPath,
		})
	}
}

// summary is the one-line status the launcher shows for the last session.
func (l *lastRun) summary() (string, bool) {
	what := l.choice.Agent
	if l.choice.Mode == ModeACPC {
		what += " (acpc)"
	}
	if l.err != nil {
		return fmt.Sprintf("%s: %v", what, firstLine(l.err.Error())), true
	}
	msg := fmt.Sprintf("%s session ended (exit %d)", what, l.code)
	if n := strings.TrimSpace(l.notices); n != "" {
		msg += " · " + firstLine(n)
	}
	return msg, l.code != 0
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}
