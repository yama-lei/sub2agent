package server

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// errCodeBadRequest marks a frame refused by validation. The session never
// starts, so nothing the peer sent reaches a path, an argv slot or a binary.
const errCodeBadRequest = "bad_request"

// validateHello checks every hello field that later becomes part of a file
// path, a CLI argument or the choice of binary. It rejects, never repairs.
func (g *Gateway) validateHello(h *proto.HelloPayload) error {
	if err := proto.ValidAgentName(h.Agent); err != nil {
		return err
	}
	// Only configured agents run. An unknown name would otherwise become a
	// generic driver that executes a binary of that name.
	if _, ok := g.cfg.Binaries[h.Agent]; !ok {
		return fmt.Errorf("agent %q is not offered by this server", h.Agent)
	}
	if (h.Agent == "omp" || h.Agent == "opencode") && h.Mode != proto.ModeACP {
		return fmt.Errorf("%s requires ACP", h.Agent)
	}
	switch h.Mode {
	case "":
		h.Mode = proto.ModePTY
	case proto.ModePTY:
	case proto.ModeACP:
		if !g.acpDriver(h.Agent).SupportsMode(proto.ModeACP) {
			return fmt.Errorf("agent %q does not support mode %q", h.Agent, h.Mode)
		}
	default:
		return fmt.Errorf("mode %q is not supported", h.Mode)
	}
	if requested, ok := h.EnvMeta[mcpLane]; ok {
		if requested != mcpRevision || h.Mode != proto.ModeACP || h.SessionID != "" {
			return fmt.Errorf("invalid MCP-over-ACP offer")
		}
	}
	if v, ok := h.EnvMeta[reattachOffer]; ok {
		first := h.SessionID == "" && v == "1" && h.EnvMeta[mcpLane] != ""
		back := h.SessionID != "" && registrationID(v)
		if h.Mode != proto.ModeACP || !first && !back {
			return fmt.Errorf("invalid %s offer", reattachOffer)
		}
	}
	if h.Replaces != "" {
		if err := proto.ValidSessionID(h.Replaces); err != nil {
			return fmt.Errorf("replaces: %w", err)
		}
		if h.SessionID != "" {
			return fmt.Errorf("replaces: not with a session_id")
		}
	}
	if h.Model != "" {
		if err := proto.ValidModel(h.Model); err != nil {
			return err
		}
	}
	if h.ResumeID != "" {
		if err := proto.ValidSessionID(h.ResumeID); err != nil {
			return fmt.Errorf("resume_id: %w", err)
		}
	}
	if h.SessionID != "" {
		if err := proto.ValidSessionID(h.SessionID); err != nil {
			return fmt.Errorf("session_id: %w", err)
		}
	}
	if err := proto.ValidClientPath(h.Cwd); err != nil {
		return fmt.Errorf("cwd: %w", err)
	}
	if err := validTranscriptHello(h.Transcripts); err != nil {
		return fmt.Errorf("transcripts: %w", err)
	}
	for name, v := range map[string]string{"os": h.OS, "shell": h.Shell, "tool_profile": h.ToolProfile} {
		if err := validLabel(v, 256); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if len(h.EnvMeta) > 32 {
		return fmt.Errorf("env_meta: %d entries, at most 32", len(h.EnvMeta))
	}
	for k, v := range h.EnvMeta {
		if err := validLabel(k, 64); err != nil {
			return fmt.Errorf("env_meta key: %w", err)
		}
		if err := validLabel(v, 1024); err != nil {
			return fmt.Errorf("env_meta %s: %w", k, err)
		}
	}
	return nil
}

// validLabel accepts short printable text: no control characters.
func validLabel(s string, max int) error {
	if len(s) > max {
		return fmt.Errorf("%d bytes, at most %d", len(s), max)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("control character in %q", s)
		}
	}
	return nil
}

// codexRolloutSessionID returns the session UUID of a codex rollout file name
// (rollout-YYYY-MM-DDTHH-MM-SS-<uuid>.jsonl), or "" when the name is not one.
func codexRolloutSessionID(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if !strings.HasPrefix(base, "rollout-") || len(base) < len("rollout-2006-01-02T15-04-05-")+36 {
		return ""
	}
	id := base[len(base)-36:]
	if base[len(base)-37] != '-' || !isUUID(id) {
		return ""
	}
	return id
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}

func (g *Gateway) acpDriver(agent string) drivers.Driver {
	if drivers.IsNativeACP(agent) {
		adapter := g.cfg.ACPBinaries[agent]
		_, agentErr := exec.LookPath(g.cfg.Binaries[agent])
		_, adapterErr := exec.LookPath(adapter)
		if g.cfg.Sandbox.Engine != "bwrap" || agentErr != nil || adapterErr != nil {
			adapter = ""
		}
		return drivers.NativeACP{Agent: agent, Adapter: adapter, Binary: g.cfg.Binaries[agent]}
	}
	return drivers.Lookup(agent, g.cfg.Binaries)
}

// ACPAgents are the configured agents that can run over ACP, as cloud
// workspaces need.
func (g *Gateway) ACPAgents() []string {
	out := []string{}
	for _, a := range g.configuredAgents() {
		if !g.acpDriver(a).SupportsMode(proto.ModeACP) {
			continue
		}
		// Offer only what is installed: the default config names every
		// agent, present or not.
		bins := []string{g.cfg.Binaries[a], g.cfg.ACPBinaries[a]}
		if a == "claude" && bins[1] == "" {
			bins[1] = "claude-agent-acp"
		}
		if installed(bins) {
			out = append(out, a)
		}
	}
	return out
}

func installed(bins []string) bool {
	for _, b := range bins {
		if b == "" {
			continue
		}
		if _, err := exec.LookPath(b); err != nil {
			return false
		}
	}
	return true
}
