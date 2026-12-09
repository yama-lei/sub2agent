package server

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/bayma888/sub2agent/internal/drivers"
	"github.com/bayma888/sub2agent/internal/proto"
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
	switch h.Mode {
	case "":
		h.Mode = proto.ModePTY
	case proto.ModePTY:
	case proto.ModeACP:
		if !drivers.Lookup(h.Agent, g.cfg.Binaries).SupportsMode(proto.ModeACP) {
			return fmt.Errorf("agent %q does not support mode %q", h.Agent, h.Mode)
		}
	default:
		return fmt.Errorf("mode %q is not supported", h.Mode)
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

// validateUpload checks a pre-launch transcript upload against the hello that
// asked for the resume: same agent, same session, a contained subpath.
func validateUpload(h *proto.HelloPayload, tu *proto.TranscriptUploadPayload) error {
	if h.ResumeID == "" {
		return fmt.Errorf("transcript upload without resume_id")
	}
	if tu.Agent != h.Agent {
		return fmt.Errorf("transcript upload for agent %q in a %q session", tu.Agent, h.Agent)
	}
	if tu.SessionID != h.ResumeID {
		return fmt.Errorf("transcript upload for session %q while resuming %q", tu.SessionID, h.ResumeID)
	}
	if err := proto.ValidSessionID(tu.SessionID); err != nil {
		return err
	}
	if tu.Subpath != "" {
		// Nested files (claude subagents) are seeded once transcript
		// continuity for them lands; until then refuse rather than guess.
		return fmt.Errorf("transcript upload subpath %q not supported", tu.Subpath)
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
