package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"syscall"
	"time"

	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/proto"
)

func welcomeCapabilities(mode proto.Mode) []string {
	if mode == proto.ModeACP {
		return []string{"acp", "reverse_mcp", "transcript_mirror"}
	}
	return []string{"pty", "reverse_mcp", "clipboard", "file_stage", "transcript_mirror"}
}

// startACP runs the session's agent over pipes for mode "acp"
// (dev-docs/spec.md §8.3): editor messages pass s.acpPolicy, then reach the
// agent directly or through the codex bridge.
func (s *Session) startACP(cmd *exec.Cmd, spec *drivers.LaunchSpec, mcpArgs []string) error {
	if spec.ACP == nil {
		return fmt.Errorf("driver %s has no ACP launch", s.agent)
	}
	s.acpPolicy = &acp.ServerPolicy{
		ShadowDir:     s.view.Path(s.shadowDir),
		ConfiguredMCP: spec.ACP.ConfiguredMCP,
		Remote:        acp.McpServerStdio{Name: "remote", Command: s.gw.selfExe, Args: mcpArgs, Env: []acp.EnvVar{}},
		SessionMeta:   spec.ACP.SessionMeta,
	}
	s.acpFresh = spec.ACP.Fresh
	if modes := spec.ACP.EditModes; len(modes) > 0 {
		s.acpModes = &acp.Modes{}
		s.bridge.AllowEdits(func() bool { return s.acpModes.AllIn(modes) })
	}
	switch spec.ACP.Translate {
	case "":
	case "codex":
		s.codex = &acp.CodexBridge{
			History:   s.keep != "" || s.ts.history(),
			ShadowDir: s.view.Path(s.shadowDir),
			Model:     s.model,
			Version:   "1",
			ToAgent:   s.writeAgent,
			ToClient:  s.emitACP,
		}
	default:
		return fmt.Errorf("unknown ACP translation %q", spec.ACP.Translate)
	}
	// Its own process group, so Shutdown can signal every child.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = &stderrLog{prefix: "session " + s.id + " " + s.agent + ": "}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", spec.Binary, err)
	}
	s.cmd = cmd
	s.acpIn = in
	s.procDone = make(chan struct{})
	s.acpReadDone = make(chan struct{})
	go s.readACPLoop(out)
	go s.waitProcessLoop()
	go s.tailTranscriptsLoop()
	go s.heartbeatLoop()
	if s.tap != nil {
		go s.tap.Watch(s.ctx, s.onTapEvent)
	}
	return nil
}

// readACPLoop turns each line the agent prints into a message for the
// editor. A line over the limit ends the session: the stream cannot be
// resynchronized.
func (s *Session) readACPLoop(out io.Reader) {
	defer close(s.acpReadDone)
	r := bufio.NewReaderSize(out, 64<<10)
	for {
		line, err := acp.ReadLine(r, acp.MaxMessageBytes)
		if len(bytes.TrimSpace(line)) > 0 {
			if s.codex != nil {
				s.codex.FromAgent(line)
			} else {
				if s.native != nil {
					line = s.nativeOutput(line)
				}
				if s.acpModes != nil {
					s.acpModes.FromAgent(line)
				}
				if s.acpFresh {
					line = acp.FreshAgent(line)
				}
				if len(line) > 0 {
					s.emitACP(line)
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("session %s: acp output: %v", s.id, err)
				s.cancelProcess()
			}
			return
		}
	}
}

// emitACP spools and sends one message to the editor.
func (s *Session) emitACP(raw []byte) {
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) {
		log.Printf("session %s: agent printed a non-JSON line (%d bytes), dropped", s.id, len(raw))
		return
	}
	env, err := proto.NewEnvelope(proto.FrameACPMsg, 0, 0, "", proto.ACPMsgPayload{JSONRPCRaw: raw})
	if err != nil {
		return
	}
	if s.re != nil {
		s.emitReattach(env, raw)
		return
	}
	s.emit(env)
}

// toAgent passes on a message that the policy let through.
func (s *Session) toAgent(raw []byte) {
	if s.native != nil && !s.nativeInput(raw) {
		return
	}
	if s.codex != nil {
		s.codex.FromClient(raw)
	} else {
		if s.acpModes != nil {
			s.acpModes.FromClient(raw)
		}
		s.writeAgent(raw)
	}
}

// writeAgent writes one message line to the agent's stdin.
func (s *Session) writeAgent(raw []byte) {
	s.acpInMu.Lock()
	defer s.acpInMu.Unlock()
	if s.acpIn == nil {
		return
	}
	line := append(bytes.TrimSpace(append([]byte{}, raw...)), '\n')
	_, _ = s.acpIn.Write(line)
}

// cancelProcess stops the agent's process group.
func (s *Session) cancelProcess() {
	if s.cmd != nil && s.cmd.Process != nil {
		select {
		case <-s.procDone:
		default:
			pid, done := s.cmd.Process.Pid, s.procDone
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			time.AfterFunc(3*time.Second, func() {
				select {
				case <-done:
				default:
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
			})
		}
	}
}

// stderrLog copies an agent's stderr to the server log, a line at a time
// and bounded, so a chatty agent cannot fill the disk.
type stderrLog struct {
	prefix string
	buf    []byte
	lines  int
}

func (l *stderrLog) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			if len(l.buf) > 4096 {
				l.buf = l.buf[:0]
			}
			return len(p), nil
		}
		if l.lines < 200 {
			l.lines++
			log.Printf("%s%s", l.prefix, bytes.TrimSpace(l.buf[:i]))
		}
		l.buf = l.buf[i+1:]
	}
}
