package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/drivers"
	"github.com/yama-lei/sub2agent/internal/netproxy"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/sandbox"
	"github.com/yama-lei/sub2agent/internal/shim"
)

const maxStageBytes = 25 << 20

// Gateway serves the WSS /v1/session endpoint and manages live sessions.
type Gateway struct {
	cfg      config.ServerConfig
	cp       controlplane.Provider
	selfExe  string
	upgrader websocket.Upgrader

	// renew, when set, renews a leased account's stored sign-in before a
	// session is seeded with it (see SetRenewer).
	renew controlplane.RenewFunc

	mu       sync.Mutex
	sessions map[string]*Session
}

// SignInRenewer is a control plane that renews stored sign-ins under a
// per-account lock; controlplane's SQLiteProvider is one.
type SignInRenewer interface {
	RenewSignIn(ctx context.Context, accountID string, renew controlplane.RenewFunc) (map[string][]byte, error)
}

// SetRenewer has the gateway renew a leased account's stored sign-in with
// fn before seeding a session with it, when the control plane can.
func (g *Gateway) SetRenewer(fn controlplane.RenewFunc) { g.renew = fn }

// acquire leases an account for req and, when it can, renews the
// account's stored sign-in first. An account whose vendor no longer takes
// its sign-in is disabled by the renewal and another one is leased; a
// renewal that merely failed (the vendor unreachable) leaves the session
// with the stored sign-in, which its CLI may still renew itself.
func (g *Gateway) acquire(ctx context.Context, req controlplane.LeaseRequest) (*controlplane.AccountLease, error) {
	rn, ok := g.cp.(SignInRenewer)
	for tries := 0; ; tries++ {
		lease, err := g.cp.AcquireLease(ctx, req)
		if err != nil || g.renew == nil || !ok || len(lease.Credentials) == 0 {
			return lease, err
		}
		creds, err := rn.RenewSignIn(ctx, lease.AccountID, g.renew)
		var refused *controlplane.Refused
		switch {
		case errors.As(err, &refused):
			log.Printf("sub2agentd: account %s is signed out (%s); leasing another", lease.AccountID, refused.Msg)
			_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseAuthFailed)
			if tries >= 4 {
				return nil, fmt.Errorf("no signed-in %s account is left: %s", req.Agent, refused.Msg)
			}
			req.ExcludeIDs = append(req.ExcludeIDs, lease.AccountID)
			continue
		case err != nil:
			log.Printf("sub2agentd: renewing account %s: %v (going on with its stored sign-in)", lease.AccountID, err)
		default:
			lease.Credentials = creds
		}
		return lease, nil
	}
}

// NewGateway creates a sub2agentd WSS gateway backed by cp.
func NewGateway(cfg config.ServerConfig, cp controlplane.Provider) (*Gateway, error) {
	if err := sandbox.CheckEngine(cfg.Sandbox); err != nil {
		return nil, err
	}
	if cfg.Sandbox.Engine == "none" {
		log.Print(sandbox.NoSandboxWarning)
	}
	exe, _ := os.Executable()
	return &Gateway{
		cfg:     cfg,
		cp:      cp,
		selfExe: exe,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  64 << 10,
			WriteBufferSize: 64 << 10,
			CheckOrigin:     func(r *http.Request) bool { return true },
		},
		sessions: map[string]*Session{},
	}, nil
}

// Handler returns the HTTP handler serving /healthz and /v1/session.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /v1/session", g.handleSession)
	return mux
}

// Close shuts down all active sessions cleanly.
func (g *Gateway) Close() {
	g.mu.Lock()
	list := make([]*Session, 0, len(g.sessions))
	for _, s := range g.sessions {
		list = append(list, s)
	}
	g.sessions = map[string]*Session{}
	g.mu.Unlock()
	for _, s := range list {
		s.Shutdown(controlplane.ReleaseNormal)
	}
}

func (g *Gateway) handleSession(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	principal, err := g.cp.Authenticate(r.Context(), token)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := g.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(32 << 20)

	// Read opening hello frame.
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var env proto.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.Type != proto.FrameHello {
		writeErrAndClose(conn, "internal", "expected hello frame")
		return
	}
	var hello proto.HelloPayload
	if err := json.Unmarshal(env.Payload, &hello); err != nil {
		writeErrAndClose(conn, errCodeBadRequest, "invalid hello payload")
		return
	}
	if err := g.validateHello(&hello); err != nil {
		log.Printf("session: user %s: rejected hello: %v", principal.UserID, err)
		writeErrAndClose(conn, errCodeBadRequest, err.Error())
		return
	}

	// Reattach to existing session if requested.
	if hello.SessionID != "" {
		g.mu.Lock()
		existing := g.sessions[hello.SessionID]
		g.mu.Unlock()
		if existing != nil {
			if existing.userID != principal.UserID {
				writeErrAndClose(conn, "auth", "session belongs to another user")
				return
			}
			existing.Attach(conn, hello.LastServerSeq, hello.Steal, true)
			return
		}
		writeErrAndClose(conn, "gone", "session expired or closed")
		return
	}

	// The server names new sessions; a client-chosen id would let one client
	// pick the key another client's reattach or sticky routing uses.
	sessID, err := crypto.RandomHex(12)
	if err != nil {
		writeErrAndClose(conn, "internal", "session id")
		return
	}

	// Read optional pre-launch sync frames (sync_bundle, mcp_tools_sync, transcript_upload)
	// before spawning the CLI so tools.json and CLAUDE.md are ready at launch.
	var syncBundle *proto.SyncBundlePayload
	var initialTools []proto.MCPToolDef
	var uploadedTranscript *proto.TranscriptUploadPayload
	var badUpload error

	// Send welcome immediately so client knows shadow_cwd & can start streaming/tools.
	sessRoot, err := os.MkdirTemp("", "sub2agent-sess-")
	if err != nil {
		writeErrAndClose(conn, "sandbox", err.Error())
		return
	}
	_ = os.Chmod(sessRoot, 0o700)
	shadowDir := filepath.Join(sessRoot, "workspace")
	accountHome := filepath.Join(sessRoot, "home")
	stageDir := filepath.Join(sessRoot, "attach")
	_ = os.MkdirAll(shadowDir, 0o700)
	_ = os.MkdirAll(stageDir, 0o700)

	lease, err := g.acquire(r.Context(), controlplane.LeaseRequest{
		Principal:     principal,
		Agent:         hello.Agent,
		Model:         hello.Model,
		StickySession: sessID,
	})
	if err != nil {
		os.RemoveAll(sessRoot)
		code := "quota"
		if errors.Is(err, controlplane.ErrAgentDenied) {
			code = "auth"
		}
		writeErrAndClose(conn, code, err.Error())
		return
	}

	welcome, _ := proto.NewEnvelope(proto.FrameWelcome, 0, env.Seq, "", proto.WelcomePayload{
		SessionID:    sessID,
		Agent:        hello.Agent,
		Mode:         hello.Mode,
		ShadowCwd:    shadowDir,
		Capabilities: welcomeCapabilities(hello.Mode),
	})
	wb, _ := json.Marshal(welcome)
	if err := conn.WriteMessage(websocket.TextMessage, wb); err != nil {
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseNormal)
		os.RemoveAll(sessRoot)
		conn.Close()
		return
	}

	// Briefly drain initial pre-spawn metadata frames sent immediately after welcome.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for i := 0; i < 4; i++ {
		_, mraw, err := conn.ReadMessage()
		if err != nil {
			break
		}
		var menv proto.Envelope
		if json.Unmarshal(mraw, &menv) != nil {
			continue
		}
		switch menv.Type {
		case proto.FrameSyncBundle:
			var sb proto.SyncBundlePayload
			if json.Unmarshal(menv.Payload, &sb) == nil {
				syncBundle = &sb
			}
		case proto.FrameMCPToolsSync:
			var mt struct {
				Tools []proto.MCPToolDef `json:"tools"`
			}
			if json.Unmarshal(menv.Payload, &mt) == nil {
				initialTools = mt.Tools
			}
		case proto.FrameTranscriptUpload:
			var tu proto.TranscriptUploadPayload
			if err := json.Unmarshal(menv.Payload, &tu); err != nil {
				badUpload = err
				break
			}
			if err := validateUpload(&hello, &tu); err != nil {
				badUpload = err
				break
			}
			uploadedTranscript = &tu
		}
		if badUpload != nil {
			break
		}
		if syncBundle != nil && initialTools != nil && (hello.ResumeID == "" || uploadedTranscript != nil) {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	if badUpload != nil {
		log.Printf("session %s: user %s: rejected transcript upload: %v", sessID, principal.UserID, badUpload)
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseNormal)
		os.RemoveAll(sessRoot)
		writeErrAndClose(conn, errCodeBadRequest, badUpload.Error())
		return
	}

	sess, err := g.startSession(sessID, principal.UserID, hello, lease, sessRoot, shadowDir, accountHome, stageDir, syncBundle, initialTools, uploadedTranscript)
	if err != nil {
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseError)
		os.RemoveAll(sessRoot)
		writeErrAndClose(conn, "sandbox", err.Error())
		return
	}

	g.mu.Lock()
	g.sessions[sessID] = sess
	g.mu.Unlock()

	sess.Attach(conn, 0, true, false)
}

func writeErrAndClose(conn *websocket.Conn, code, msg string) {
	env, _ := proto.NewEnvelope(proto.FrameError, 0, 0, "", map[string]any{
		"code":    code,
		"message": msg,
	})
	b, _ := json.Marshal(env)
	_ = conn.WriteMessage(websocket.TextMessage, b)
	_ = conn.Close()
}

// Session owns one running sandboxed CLI PTY and its Reverse-MCP bridge.
type Session struct {
	id          string
	userID      string
	agent       string
	model       string
	shadowDir   string
	accountHome string
	stageDir    string
	sessRoot    string
	lease       *controlplane.AccountLease
	gw          *Gateway

	mode         proto.Mode
	cmd          *exec.Cmd
	ptmx         *os.File
	acpIn        io.WriteCloser    // mode "acp": the agent's stdin
	acpInMu      sync.Mutex        // one message per write
	acpPolicy    *acp.ServerPolicy // mode "acp": filter for editor messages
	codex        *acp.CodexBridge  // mode "acp" with codex: ACP <-> app-server
	acpReadDone  chan struct{}     // closed once the agent's stdout is drained
	bridge       *shim.Bridge
	tap          *drivers.Tap
	proxyCleanup func()
	spool        *Spool

	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	conn        *websocket.Conn
	writeMu     sync.Mutex
	clipWaiters map[string]chan shim.ClipResult
	linger      *time.Timer
	closed      bool
	exitCode    int
	exited      bool
	procDone    chan struct{} // closed once cmd.Wait has returned

	tailStart map[string]int64 // seeded transcript -> bytes the client already has; set before tailing starts

	creds *sandbox.CredentialWatch // nil until the account home is seeded
}

func (g *Gateway) startSession(
	id, userID string,
	hello proto.HelloPayload,
	lease *controlplane.AccountLease,
	sessRoot, shadowDir, accountHome, stageDir string,
	syncBundle *proto.SyncBundlePayload,
	initialTools []proto.MCPToolDef,
	uploadedTranscript *proto.TranscriptUploadPayload,
) (*Session, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		id:          id,
		userID:      userID,
		agent:       hello.Agent,
		model:       hello.Model,
		mode:        hello.Mode,
		shadowDir:   shadowDir,
		accountHome: accountHome,
		stageDir:    stageDir,
		sessRoot:    sessRoot,
		lease:       lease,
		gw:          g,
		spool:       NewSpool(g.cfg.SpoolBytes),
		ctx:         ctx,
		cancel:      cancel,
		clipWaiters: map[string]chan shim.ClipResult{},
	}

	if err := sandbox.SeedAccountHome(accountHome, shadowDir, lease.ConfigDir, hello.Agent, lease.Credentials); err != nil {
		cancel()
		return nil, err
	}
	s.creds = sandbox.WatchCredentials(accountHome, hello.Agent, lease.Credentials)

	// Seed uploaded transcript for --resume continuity if client sent one.
	if uploadedTranscript != nil && uploadedTranscript.DataB64 != "" {
		raw, err := base64.StdEncoding.DecodeString(uploadedTranscript.DataB64)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("transcript upload: %w", err)
		}
		if err := s.seedTranscript(uploadedTranscript, raw); err != nil {
			cancel()
			return nil, err
		}
	}

	br, err := shim.NewBridge(initialTools, s.onMCPCall, s.onMCPDrop, s.onClipReq)
	if err != nil {
		cancel()
		return nil, err
	}
	s.bridge = br

	shimBinDir, err := sandbox.PrepareShadow(shadowDir, hello.Cwd, hello.Agent, g.selfExe, br.ClipFile(), syncBundle)
	if err != nil {
		br.Close()
		cancel()
		return nil, err
	}

	// The session's only route out: the account's proxy, else the host's.
	upstream := lease.ProxyURL
	if upstream == "" {
		upstream = HostProxyURL()
	}
	egressSock := filepath.Join(br.Dir(), "egress.sock")
	egress, err := netproxy.StartEgress(egressSock, upstream, !g.cfg.Sandbox.BlockPrivateNet)
	if err != nil {
		br.Close()
		cancel()
		return nil, fmt.Errorf("egress proxy: %w", err)
	}
	proxyCleanup := egress.Close
	netw := sandbox.Network{SelfExe: g.selfExe, EgressSocket: egressSock}
	if g.cfg.Sandbox.Engine == "none" {
		if netw.HostProxyURL, err = egress.ListenTCP(); err != nil {
			proxyCleanup()
			br.Close()
			cancel()
			return nil, err
		}
	}
	s.proxyCleanup = proxyCleanup

	drv := drivers.Lookup(hello.Agent, g.cfg.Binaries)
	if cd, ok := drv.(*drivers.ClaudeDriver); ok {
		cd.ACPBinary = g.cfg.ACPBinaries["claude"]
	}
	var safeSettings map[string]any
	if syncBundle != nil {
		safeSettings = syncBundle.SafeSettings
	}
	spec, err := drv.Prepare(drivers.PrepareInput{
		ShadowDir:    shadowDir,
		AccountHome:  accountHome,
		MCPCommand:   append([]string{g.selfExe}, br.MCPArgs()...),
		RemoteTools:  mcpToolNames(initialTools),
		Model:        hello.Model,
		ResumeID:     hello.ResumeID,
		Mode:         hello.Mode,
		SafeSettings: safeSettings,
		IsRoot:       os.Geteuid() == 0,
	})
	if err != nil {
		proxyCleanup()
		br.Close()
		cancel()
		return nil, err
	}

	// Wire clipboard shim PATH, proxy env, and passive tap.js for Claude.
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	spec.Env["PATH"] = shimBinDir + ":" + os.Getenv("PATH")
	spec.Env["DISPLAY"] = ":0"
	spec.Env[shim.ClipFileEnv] = br.ClipFile()
	spec.Env["TERM"] = "xterm-256color"
	for k, v := range lease.Env {
		spec.Env[k] = v
	}
	var roBinds []string
	var rwBinds = []string{shadowDir, accountHome, stageDir, br.Dir()}
	if hello.Agent == "claude" {
		if tap, tapEnv, err := drivers.NewTap(); err == nil {
			s.tap = tap
			for k, v := range tapEnv {
				spec.Env[k] = v
			}
			rwBinds = append(rwBinds, tap.Dir)
		}
	}
	if g.selfExe != "" {
		roBinds = append(roBinds, g.selfExe)
	}

	cmd, err := sandbox.BuildCommand(g.cfg.Sandbox, spec, rwBinds, roBinds, netw)
	if err != nil {
		if s.tap != nil {
			s.tap.Close()
		}
		proxyCleanup()
		br.Close()
		cancel()
		return nil, err
	}
	if hello.Mode == proto.ModeACP {
		if err := s.startACP(cmd, spec, br.MCPArgs()); err != nil {
			if s.tap != nil {
				s.tap.Close()
			}
			proxyCleanup()
			br.Close()
			cancel()
			return nil, err
		}
		return s, nil
	}
	cols := hello.Cols
	rows := hello.Rows
	if cols == 0 {
		cols = 120
	}
	if rows == 0 {
		rows = 40
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		if s.tap != nil {
			s.tap.Close()
		}
		proxyCleanup()
		br.Close()
		cancel()
		return nil, fmt.Errorf("start pty (%s): %w", spec.Binary, err)
	}
	s.cmd = cmd
	s.ptmx = ptmx
	s.procDone = make(chan struct{})

	go s.readPTYLoop(spec.TerminalReplies)
	go s.waitProcessLoop()
	go s.tailTranscriptsLoop()
	go s.heartbeatLoop()
	if s.tap != nil {
		go s.tap.Watch(ctx, s.onTapEvent)
	}
	return s, nil
}

// seedTranscript writes an uploaded transcript where the agent will look for
// it on --resume. The upload was validated against the hello; the containment
// check repeats it here so no caller can skip it.
func (s *Session) seedTranscript(tu *proto.TranscriptUploadPayload, raw []byte) error {
	if s.agent != "claude" {
		return nil // other agents: transcript continuity lands with their drivers
	}
	if err := proto.ValidSessionID(tu.SessionID); err != nil {
		return err
	}
	dir := filepath.Join(s.accountHome, ".claude", "projects", encodeShadowProject(s.shadowDir))
	dst := filepath.Join(dir, tu.SessionID+".jsonl")
	if filepath.Dir(dst) != dir {
		return fmt.Errorf("transcript %q escapes %s", tu.SessionID, dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		return err
	}
	// The client already holds these lines; mirror only what the CLI appends.
	if s.tailStart == nil {
		s.tailStart = map[string]int64{}
	}
	s.tailStart[dst] = int64(len(raw))
	return nil
}

func encodeShadowProject(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func (s *Session) readPTYLoop(replies map[string]string) {
	buf := make([]byte, 32<<10)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			// Auto-reply to required terminal probes if no client attached or probe is driver-specific.
			for ask, ans := range replies {
				if strings.Contains(string(chunk), ask) {
					_, _ = s.ptmx.Write([]byte(ans))
				}
			}
			env, _ := proto.NewEnvelope(proto.FramePTYOut, 0, 0, "", map[string]string{
				"data_b64": base64.StdEncoding.EncodeToString(chunk),
			})
			s.emit(env)
		}
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return
		}
	}
}

func (s *Session) waitProcessLoop() {
	if s.acpReadDone != nil {
		// Wait closes the stdout pipe: read it to the end first.
		<-s.acpReadDone
	}
	err := s.cmd.Wait()
	close(s.procDone)
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = 1
		}
	}
	s.mu.Lock()
	s.exited = true
	s.exitCode = code
	s.mu.Unlock()

	env, _ := proto.NewEnvelope(proto.FrameClose, 0, 0, "", map[string]any{
		"reason":    "process_exited",
		"exit_code": code,
	})
	s.emit(env)
	s.Shutdown(controlplane.ReleaseNormal)
}

func (s *Session) onTapEvent(ev drivers.TapEvent) {
	if ev.RateLimited {
		_ = s.gw.cp.ReleaseLease(context.Background(), s.lease.LeaseID, controlplane.ReleaseRateLimited)
	}
	if ev.Kind == "usage" && (ev.InputTokens > 0 || ev.OutputToken > 0) {
		model := ev.Model
		if model == "" {
			model = s.model
		}
		_ = s.gw.cp.ReportUsage(context.Background(), s.lease.LeaseID, controlplane.UsageReport{
			SessionID:    s.id,
			Agent:        s.agent,
			Model:        model,
			InputTokens:  ev.InputTokens,
			OutputTokens: ev.OutputToken,
			CacheRead:    ev.CacheRead,
			CacheCreate:  ev.CacheCreate,
		})
		s.sendControl(proto.FrameUsage, "", proto.UsagePayload{
			InputTokens:  ev.InputTokens,
			OutputTokens: ev.OutputToken,
			CacheRead:    ev.CacheRead,
			CacheCreate:  ev.CacheCreate,
		})
	}
}

func (s *Session) tailTranscriptsLoop() {
	offsets := map[string]int64{}
	for p, n := range s.tailStart {
		offsets[p] = n
	}
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			var pattern string
			switch s.agent {
			case "claude":
				pattern = filepath.Join(s.accountHome, ".claude", "projects", "*", "*.jsonl")
			case "codex":
				pattern = filepath.Join(s.accountHome, ".codex", "sessions", "*", "*", "*", "*.jsonl")
			default:
				continue
			}
			files, _ := filepath.Glob(pattern)
			for _, fpath := range files {
				f, err := os.Open(fpath)
				if err != nil {
					continue
				}
				off := offsets[fpath]
				if _, err := f.Seek(off, io.SeekStart); err != nil {
					f.Close()
					continue
				}
				sc := bufio.NewScanner(f)
				sc.Buffer(make([]byte, 64<<10), 4<<20)
				var lines []string
				for sc.Scan() {
					if l := strings.TrimSpace(sc.Text()); l != "" {
						lines = append(lines, l)
					}
				}
				if pos, err := f.Seek(0, io.SeekCurrent); err == nil {
					offsets[fpath] = pos
				}
				f.Close()
				if len(lines) > 0 {
					sid := strings.TrimSuffix(filepath.Base(fpath), ".jsonl")
					if s.agent == "codex" {
						sid = codexRolloutSessionID(fpath)
					}
					if proto.ValidSessionID(sid) != nil {
						continue
					}
					s.sendControl(proto.FrameTranscriptSync, "", proto.TranscriptSyncPayload{
						Agent:     s.agent,
						SessionID: sid,
						Offset:    off,
						Lines:     lines,
					})
				}
			}
		}
	}
}

func (s *Session) onMCPCall(c shim.Call) {
	s.sendControl(proto.FrameMCPCall, c.ID, proto.MCPCallPayload{
		CallID:    c.ID,
		Name:      c.Name,
		Arguments: c.Arguments,
	})
}

func (s *Session) onMCPDrop(callID string) {
	s.sendControl(proto.FrameMCPCancel, callID, map[string]string{"call_id": callID})
}

func (s *Session) onClipReq(ctx context.Context, mimeTypes []string) (shim.ClipResult, error) {
	reqID, _ := crypto.RandomHex(8)
	ch := make(chan shim.ClipResult, 1)
	s.mu.Lock()
	s.clipWaiters[reqID] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clipWaiters, reqID)
		s.mu.Unlock()
	}()
	s.sendControl(proto.FrameClipReq, reqID, map[string]any{
		"req_id":     reqID,
		"mime_types": mimeTypes,
	})
	select {
	case res := <-ch:
		return res, nil
	case <-ctx.Done():
		return shim.ClipResult{}, ctx.Err()
	}
}

func (s *Session) sendControl(typ proto.FrameType, id string, payload any) {
	env, err := proto.NewEnvelope(typ, 0, 0, id, payload)
	if err != nil {
		return
	}
	s.emit(env)
}

// emit numbers env from the spool and sends it to the attached client, if
// any. Numbering and sending happen under one lock, so the client sees seq in
// order and a reattach replays exactly what it missed (dev-docs/spec.md §4.3).
func (s *Session) emit(env proto.Envelope) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, raw, err := s.spool.Append(env)
	if err != nil {
		return
	}
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	if c != nil {
		s.writeLocked(c, raw)
	}
}

// writeLocked writes one frame with s.writeMu held. A write that cannot
// finish in time (a tunnel that stopped reading) closes the connection, so
// the read loop detaches it and the session lingers for a reattach.
func (s *Session) writeLocked(c *websocket.Conn, raw []byte) {
	_ = c.SetWriteDeadline(time.Now().Add(3 * s.gw.cfg.KeepaliveInterval()))
	if err := c.WriteMessage(websocket.TextMessage, raw); err != nil {
		_ = c.Close()
	}
}

// Attach binds a client WebSocket connection to this session, replaying missed spool frames.
// resumed is true for a client coming back to the session (hello with a
// session_id): it is sent a welcome and everything after lastServerSeq.
func (s *Session) Attach(conn *websocket.Conn, lastServerSeq uint64, steal, resumed bool) {
	s.writeMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.writeMu.Unlock()
		writeErrAndClose(conn, "gone", "session closed")
		return
	}
	if s.conn != nil {
		if !steal {
			s.mu.Unlock()
			s.writeMu.Unlock()
			writeErrAndClose(conn, "busy", "session already attached (pass --steal to take over)")
			return
		}
		_ = s.conn.Close()
	}
	if s.linger != nil {
		s.linger.Stop()
		s.linger = nil
	}
	s.conn = conn
	s.mu.Unlock()

	// A new session replays from 0 too: the CLI starts before the first
	// Attach, and what it printed in between is only in the spool.
	replay, ok := s.spool.ReplaySince(lastServerSeq)
	if resumed {
		welcome, _ := proto.NewEnvelope(proto.FrameWelcome, 0, 0, "", proto.WelcomePayload{
			SessionID: s.id,
			Agent:     s.agent,
			Mode:      s.mode,
			ShadowCwd: s.shadowDir,
			Resumed:   true,
			Gap:       !ok,
		})
		wb, _ := json.Marshal(welcome)
		s.writeLocked(conn, wb)
	}
	for _, raw := range replay {
		s.writeLocked(conn, raw)
	}
	s.writeMu.Unlock()

	// Keepalive: ping every interval; a client silent (no frame, no pong)
	// for three intervals is gone, even if a tunnel keeps its socket open.
	every := s.gw.cfg.KeepaliveInterval()
	alive := func() { _ = conn.SetReadDeadline(time.Now().Add(3 * every)) }
	alive()
	conn.SetPongHandler(func(string) error { alive(); return nil })
	stopPing := make(chan struct{})
	defer close(stopPing)
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-t.C:
				if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(every)) != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	// Read loop for this attached WebSocket.
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			break
		}
		alive()
		var env proto.Envelope
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		s.handleClientFrame(env)
	}

	// Detach & start idle hibernation linger timer.
	s.mu.Lock()
	if s.conn == conn {
		s.conn = nil
		if !s.closed && !s.exited {
			dur := s.gw.cfg.IdleDuration()
			s.linger = time.AfterFunc(dur, func() {
				log.Printf("session %s idle linger expired (%s), shutting down", s.id, dur)
				s.Shutdown(controlplane.ReleaseIdleEvicted)
			})
		}
	}
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *Session) handleClientFrame(env proto.Envelope) {
	switch env.Type {
	case proto.FrameACPMsg:
		if s.acpPolicy == nil {
			return
		}
		var p proto.ACPMsgPayload
		if json.Unmarshal(env.Payload, &p) != nil || len(p.JSONRPCRaw) == 0 {
			return
		}
		fwd, reply := s.acpPolicy.FilterClient(p.JSONRPCRaw)
		if reply != nil {
			s.emitACP(reply)
		}
		if fwd != nil {
			if s.codex != nil {
				s.codex.FromClient(fwd)
			} else {
				s.writeAgent(fwd)
			}
		}

	case proto.FramePTYIn:
		if s.ptmx == nil {
			return
		}
		var p struct {
			DataB64 string `json:"data_b64"`
		}
		if json.Unmarshal(env.Payload, &p) == nil {
			if data, err := base64.StdEncoding.DecodeString(p.DataB64); err == nil {
				_, _ = s.ptmx.Write(data)
			}
		}

	case proto.FramePTYResize:
		var p struct {
			Cols uint16 `json:"cols"`
			Rows uint16 `json:"rows"`
		}
		if s.ptmx != nil && json.Unmarshal(env.Payload, &p) == nil && p.Cols > 0 && p.Rows > 0 {
			_ = pty.Setsize(s.ptmx, &pty.Winsize{Cols: p.Cols, Rows: p.Rows})
		}

	case proto.FrameMCPToolsSync:
		var p struct {
			Tools []proto.MCPToolDef `json:"tools"`
		}
		if json.Unmarshal(env.Payload, &p) == nil {
			_ = s.bridge.UpdateTools(p.Tools)
		}

	case proto.FrameMCPResult:
		var res proto.MCPResultPayload
		if json.Unmarshal(env.Payload, &res) == nil {
			_ = s.bridge.Answer(shim.Result{
				ID:      res.CallID,
				Content: res.Content,
				IsError: res.IsError,
			})
		}

	case proto.FrameClipResp:
		var p struct {
			ReqID    string `json:"req_id"`
			MimeType string `json:"mime_type"`
			DataB64  string `json:"data_b64"`
			Empty    bool   `json:"empty"`
		}
		if json.Unmarshal(env.Payload, &p) == nil {
			data, _ := base64.StdEncoding.DecodeString(p.DataB64)
			s.mu.Lock()
			ch := s.clipWaiters[p.ReqID]
			s.mu.Unlock()
			if ch != nil {
				select {
				case ch <- shim.ClipResult{MimeType: p.MimeType, Data: data, Empty: p.Empty}:
				default:
				}
			}
		}

	case proto.FrameFileStage:
		var p struct {
			ReqID    string `json:"req_id"`
			Filename string `json:"filename"`
			DataB64  string `json:"data_b64"`
		}
		if json.Unmarshal(env.Payload, &p) == nil {
			raw, err := base64.StdEncoding.DecodeString(p.DataB64)
			if err != nil || len(raw) > maxStageBytes {
				return
			}
			base := filepath.Base(p.Filename)
			if base == "" || base == "." || base == "/" {
				base = "attachment.bin"
			}
			id, _ := crypto.RandomHex(4)
			dst := filepath.Join(s.stageDir, id+"-"+base)
			if err := os.WriteFile(dst, raw, 0o600); err == nil {
				s.sendControl(proto.FrameFileStaged, p.ReqID, map[string]string{
					"req_id":      p.ReqID,
					"remote_path": dst,
				})
			}
		}

	case proto.FrameClose:
		s.Shutdown(controlplane.ReleaseNormal)
	}
}

// Shutdown terminates the remote CLI process group, releases the lease, and cleans ephemeral files.
func (s *Session) Shutdown(reason controlplane.ReleaseReason) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.linger != nil {
		s.linger.Stop()
		s.linger = nil
	}
	conn := s.conn
	s.conn = nil
	exited := s.exited
	s.mu.Unlock()

	s.cancel()
	s.gw.mu.Lock()
	if s.gw.sessions[s.id] == s {
		delete(s.gw.sessions, s.id)
	}
	s.gw.mu.Unlock()

	if s.cmd != nil && s.cmd.Process != nil && !exited {
		// Signal the group only while the leader is unreaped: once Wait has
		// returned, the pid (and so the group id) may already belong to
		// another process.
		pid, done := s.cmd.Process.Pid, s.procDone
		select {
		case <-done:
		default:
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
	if s.ptmx != nil {
		_ = s.ptmx.Close()
	}
	if s.acpIn != nil {
		_ = s.acpIn.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
	if s.bridge != nil {
		s.bridge.Close()
	}
	if s.tap != nil {
		s.tap.Close()
	}
	if s.proxyCleanup != nil {
		s.proxyCleanup()
	}
	finish := func() {
		// The CLI may rewrite its credentials while exiting: store them only
		// once it is gone, and keep the lease (the account slot) until then.
		if s.procDone != nil {
			select {
			case <-s.procDone:
			case <-time.After(5 * time.Second):
			}
		}
		s.writeBackCredentials()
		if s.lease != nil {
			_ = s.gw.cp.ReleaseLease(context.Background(), s.lease.LeaseID, reason)
		}
		if s.sessRoot != "" {
			_ = os.RemoveAll(s.sessRoot)
		}
	}
	if s.cmd != nil && s.cmd.Process != nil && !exited {
		go finish()
	} else {
		finish()
	}
}

// heartbeatLoop renews the lease at a third of its TTL and stores any
// credential the CLI refreshed meanwhile.
func (s *Session) heartbeatLoop() {
	if s.lease == nil {
		return
	}
	every := time.Until(s.lease.ExpiresAt) / 3
	if every < 50*time.Millisecond {
		every = 50 * time.Millisecond
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			if err := s.gw.cp.Heartbeat(s.ctx, s.lease.LeaseID); err != nil && s.ctx.Err() == nil {
				log.Printf("session %s: lease heartbeat: %v", s.id, err)
			}
			s.writeBackCredentials()
		}
	}
}

// writeBackCredentials stores credential files the CLI changed since the
// last write-back.
func (s *Session) writeBackCredentials() {
	if s.creds == nil || s.lease == nil {
		return
	}
	changed := s.creds.Changes()
	if len(changed) == 0 {
		return
	}
	if err := s.gw.cp.StoreCredentials(context.Background(), s.lease.AccountID, changed); err != nil {
		log.Printf("session %s: store refreshed credentials of account %s: %v", s.id, s.lease.AccountID, err)
		return
	}
	s.creds.Commit(changed)
}

// mcpToolNames lists the names of the client's remote tools.
func mcpToolNames(defs []proto.MCPToolDef) []string {
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	return names
}

// HostProxyURL is the proxy the server host itself uses, if any; sessions
// whose account has no proxy leave through it.
func HostProxyURL() string {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "HTTP_PROXY", "http_proxy"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}
