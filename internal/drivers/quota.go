package drivers

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// Quota reads go through each agent's own CLI, the way its user would
// look: no vendor endpoint is called by the server itself.
//
//   - claude: `claude -p /usage`, which Claude Code answers itself from its
//     usage endpoint (no model turn); its verbose JSON carries the windows
//     as usage_report.rate_limits.limits.
//   - agy: `agy usage --json` (agy 1.5.22+), agy's read-only quota command.
//   - codex: one minimal turn on QuotaPingModel; the rate limits the
//     backend sends with it land in the rollout (read like a session's).

// QuotaPingModel is the model of codex's quota ping: the cheapest one.
const QuotaPingModel = "gpt-6-luna"

// QuotaReadable says whether agent's quota can be read.
func QuotaReadable(agent string) bool {
	return agent == "claude" || agent == "codex" || agent == "agy"
}

// QuotaSpec is the launch of agent's quota read in an account home.
func QuotaSpec(agent, binary, accountHome, workDir string, isRoot bool) (*LaunchSpec, error) {
	if binary == "" {
		binary = agent
	}
	spec := &LaunchSpec{Binary: binary, WorkDir: workDir, Env: map[string]string{"HOME": accountHome}}
	switch agent {
	case "claude":
		spec.Args = []string{"-p", "/usage", "--output-format", "json", "--verbose",
			"--tools", "", "--strict-mcp-config", "--setting-sources", "", "--no-session-persistence", "--no-chrome"}
		spec.Env["CLAUDE_CONFIG_DIR"] = filepath.Join(accountHome, ".claude")
		spec.Env["DISABLE_AUTOUPDATER"] = "1"
		spec.Env["DISABLE_TELEMETRY"] = "1"
		spec.Env["DISABLE_ERROR_REPORTING"] = "1"
		spec.Env["ENABLE_CLAUDEAI_MCP_SERVERS"] = "false"
		if isRoot {
			spec.Env["IS_SANDBOX"] = "1"
		}
	case "codex":
		spec.Args = []string{"exec", "--skip-git-repo-check", "--sandbox", "read-only",
			"-c", `approval_policy="never"`,
			"-c", "allow_login_shell=false",
			"-c", "check_for_update_on_startup=false",
			"-c", "notify=[]",
		}
		for _, f := range codexDisabledFeatures {
			spec.Args = append(spec.Args, "--disable", f)
		}
		spec.Args = append(spec.Args, "--model", QuotaPingModel, "Reply with the single word OK.")
		spec.Env["CODEX_HOME"] = filepath.Join(accountHome, ".codex")
	case "agy":
		spec.Args = []string{"usage", "--json"}
	default:
		return nil, fmt.Errorf("%s has no quota read", agent)
	}
	return spec, nil
}

// ParseClaudeQuota reads `claude -p /usage --output-format json --verbose`.
func ParseClaudeQuota(out []byte) ([]proto.QuotaWindow, error) {
	var all []struct {
		Type    string `json:"type"`
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
		Report  *struct {
			RateLimits *struct {
				Limits *[]struct {
					Kind     string   `json:"kind"`
					Percent  *float64 `json:"percent"`
					ResetsAt string   `json:"resets_at"`
				} `json:"limits"`
			} `json:"rate_limits"`
		} `json:"usage_report"`
	}
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, fmt.Errorf("Claude Code's /usage answer is not its JSON: %s", clip(string(out)))
	}
	result := ""
	for _, m := range all {
		if m.Type == "result" {
			if m.IsError {
				return nil, fmt.Errorf("Claude Code: %s", clip(m.Result))
			}
			result = m.Result
		}
	}
	for _, m := range all {
		if m.Report == nil || m.Report.RateLimits == nil || m.Report.RateLimits.Limits == nil {
			continue
		}
		windows := []proto.QuotaWindow{}
		for _, l := range *m.Report.RateLimits.Limits {
			if l.Percent == nil {
				continue
			}
			name := l.Kind
			switch l.Kind {
			case "session":
				name = "5h"
			case "weekly_all":
				name = "weekly"
			}
			windows = append(windows, proto.QuotaWindow{Name: name, UsedPercent: *l.Percent, ResetsAt: unixOf(l.ResetsAt)})
		}
		return windows, nil
	}
	if result == "" {
		return nil, errors.New("Claude Code's /usage gave no limits")
	}
	return nil, fmt.Errorf("Claude Code's /usage gave no limits: %s", clip(result))
}

// ParseAgyQuota reads `agy usage --json`.
func ParseAgyQuota(out []byte) ([]proto.QuotaWindow, error) {
	var r struct {
		Status   string `json:"status"`
		Response string `json:"response"`
		Command  *struct {
			Data *struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Window    string   `json:"window"`
						Remaining *float64 `json:"remaining_fraction"`
						ResetTime string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("agy usage's answer is not its JSON: %s", clip(string(out)))
	}
	if r.Status != "SUCCESS" || r.Command == nil || r.Command.Data == nil {
		msg := r.Response
		if msg == "" {
			msg = r.Status
		}
		return nil, fmt.Errorf("agy usage: %s", clip(msg))
	}
	windows := []proto.QuotaWindow{}
	for _, g := range r.Command.Data.Groups {
		for _, b := range g.Buckets {
			if b.Remaining == nil {
				continue
			}
			used := math.Round((1-*b.Remaining)*1000) / 10
			windows = append(windows, proto.QuotaWindow{Group: g.Name, Name: b.Window, UsedPercent: used, ResetsAt: unixOf(b.ResetTime)})
		}
	}
	return windows, nil
}

func unixOf(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.Unix()
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}
