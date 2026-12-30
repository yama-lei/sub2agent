package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	"github.com/yama-lei/sub2agent/internal/usage"
	"github.com/yama-lei/sub2agent/internal/userhome"
)

const maxStageBytes = 25 << 20

// Gateway serves the WSS /v1/session endpoint and manages live sessions.
type Gateway struct {
	cfg      config.ServerConfig
	cp       controlplane.Provider
	homes    *userhome.Store // nil without a data_dir
	selfExe  string
	upgrader websocket.Upgrader

	// renew, when set, renews a leased account's stored sign-in before a
	// session is seeded with it (see SetRenewer).
	renew controlplane.RenewFunc

	// pushMu serializes `sub sync` appends (transcripts_push.go).
	pushMu sync.Mutex

	// quotaEvery is how often an account's quota is read after use
	// (cfg.QuotaAfterUse); 0 never.
	quotaEvery time.Duration
	accounts   accountQueue
	quota      quotaState

	mu       sync.Mutex
	sessions map[string]*Session
	keepers  map[string]*Session // by kept history folder
	held     map[string]*Session // ended ones a client may still read

	// Machines, when set before Handler, takes the connections of
	// "sub mcp serve" (see package mcphub).
	Machines http.HandlerFunc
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
		if err != nil || g.renew == nil || !ok || len(lease.Credentials) == 0 || controlplane.IsAPIKeyMethod(lease.Method) {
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
	quotaEvery, err := cfg.QuotaAfterUseInterval()
	if err != nil {
		return nil, err
	}
	var homes *userhome.Store
	if cfg.DataDir != "" {
		if homes, err = userhome.Open(cfg.DataDir); err != nil {
			return nil, fmt.Errorf("user homes: %w", err)
		}
	}
	exe, _ := os.Executable()
	return &Gateway{
		homes:      homes,
		cfg:        cfg,
		cp:         cp,
		quotaEvery: quotaEvery,
		selfExe:    exe,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  64 << 10,
			WriteBufferSize: 64 << 10,
			CheckOrigin:     func(r *http.Request) bool { return true },
		},
		sessions: map[string]*Session{},
		keepers:  map[string]*Session{},
		held:     map[string]*Session{},
	}, nil
}

// Handler returns the HTTP handler serving /healthz, /v1/session and the
// key-authenticated account reads (/v1/sync, /v1/me, /v1/usage).
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /v1/session", g.handleSession)
	mux.HandleFunc("GET "+proto.MachinePath, func(w http.ResponseWriter, r *http.Request) {
		if g.Machines == nil {
			http.Error(w, "this server has no MCP endpoint ([mcp] is off)", http.StatusNotFound)
			return
		}
		g.Machines(w, r)
	})
	mux.HandleFunc("POST "+proto.SyncPath, g.handleSync)
	mux.HandleFunc("DELETE "+proto.SyncPath, g.handleSync)
	mux.HandleFunc("POST "+proto.TranscriptsPlanPath, g.handleTranscriptsPlan)
	mux.HandleFunc("POST "+proto.TranscriptsAppendPath, g.handleTranscriptsAppend)
	mux.HandleFunc("GET "+proto.MePath, g.handleMe)
	mux.HandleFunc("GET "+proto.UsagePath, g.handleUsage)
	mux.HandleFunc("GET "+proto.QuotaPath, g.handleQuota)
	mux.HandleFunc("POST "+proto.QuotaRefreshPath, g.handleQuotaRefresh)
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
		s.mu.Lock()
		if s.endNote == "" {
			s.endNote = controlplane.EndRestart
		}
		s.mu.Unlock()
		s.Shutdown(controlplane.ReleaseNormal)
	}
	// Histories are saved after their CLIs exit: do not leave before that.
	g.mu.Lock()
	var keeping []*Session
	for _, s := range g.keepers {
		keeping = append(keeping, s)
	}
	g.mu.Unlock()
	for _, s := range keeping {
		s.Shutdown(controlplane.ReleaseNormal)
		select {
		case <-s.historySaved:
		case <-time.After(10 * time.Second):
		}
	}
}

func (g *Gateway) handleSession(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	principal, err := g.cp.Authenticate(r.Context(), token)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	g.serveSession(w, r, principal, token)
}

// SessionHandler serves /v1/session for a caller the server has already
// identified: a cloud workspace reaches it over a private socket and holds
// no key. principal is asked on every connection; it must refuse a user who
// may no longer run sessions. Only the named agent can be started. The CLI's
// history is kept in historyDir from one session to the next, and a session
// ends as soon as its connection does: the workspace starts another one.
// With ask, sessions ignore a starting mode of the user that asks less.
func (g *Gateway) SessionHandler(agent, historyDir string, ask bool, principal func(context.Context) (*controlplane.Principal, error)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/session", func(w http.ResponseWriter, r *http.Request) {
		p, err := principal(r.Context())
		if err != nil || (len(p.AllowedAgents) > 0 && !slices.Contains(p.AllowedAgents, agent)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		scoped := *p
		scoped.AllowedAgents = []string{agent}
		g.claimHistory(historyDir)
		ctx := withHistory(r.Context(), historyDir)
		if ask {
			ctx = withAsking(ctx)
		}
		g.serveSession(w, r.WithContext(ctx), &scoped, "")
	})
	return mux
}

// serveSession runs one connection for principal. token is the login key that
// identified it, which opens the transcript archive; "" for a caller without one.
func (g *Gateway) serveSession(w http.ResponseWriter, r *http.Request, principal *controlplane.Principal, token string) {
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

	// A cloud workspace's tools can reach this handler too: it starts the
	// agent over ACP and nothing else, and attaches to no other session.
	if historyFrom(r.Context()) != "" && (hello.Mode != proto.ModeACP || hello.SessionID != "") {
		writeErrAndClose(conn, errCodeBadRequest, "a cloud workspace starts a new ACP session only")
		return
	}

	// Reattach to existing session if requested.
	if hello.SessionID != "" {
		if existing := g.find(hello.SessionID); existing != nil {
			if len(principal.AllowedAgents) > 0 && !slices.Contains(principal.AllowedAgents, existing.agent) {
				writeErrAndClose(conn, "auth", "agent not allowed")
				return
			}
			if existing.userID != principal.UserID {
				writeErrAndClose(conn, "auth", "session belongs to another user")
				return
			}
			if existing.mcp != nil && !existing.mayReattach(&hello) {
				writeErrAndClose(conn, "gone", "ACP provider belongs to another connection")
				return
			}
			existing.Attach(conn, hello.LastServerSeq, hello.Steal, true)
			return
		}
		writeErrAndClose(conn, "gone", "session expired or closed")
		return
	}

	if hello.Replaces != "" && historyFrom(r.Context()) == "" {
		g.replace(r.Context(), hello.Replaces, principal.UserID)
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
	var provider *mcpProvider
	useACPTools := hello.EnvMeta[mcpLane] == mcpRevision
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

	// A cloud workspace does not queue: it learns at once that no account is
	// free, and stops an idle agent of its own to get one.
	waits := hello.EnvMeta[queueOffer] == "1" && historyFrom(r.Context()) == ""
	lease, err := g.acquireInTurn(r.Context(), conn, waits, controlplane.LeaseRequest{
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
		msg := err.Error()
		if errors.Is(err, controlplane.ErrNoAccount) {
			msg = NoFreeAccount(hello.Agent)
		}
		writeErrAndClose(conn, code, msg)
		return
	}

	dev := leaseDevice(lease)
	view := g.sandboxView(dev, accountHome, shadowDir, stageDir, hello.Cwd)
	ts := g.openTranscripts(r.Context(), principal, token, &hello, view.Path(shadowDir), view.Path(accountHome))
	wp := proto.WelcomePayload{
		SessionID:    sessID,
		Agent:        hello.Agent,
		Mode:         hello.Mode,
		ShadowCwd:    view.Path(shadowDir),
		Capabilities: welcomeCapabilities(hello.Mode),
	}
	if useACPTools {
		wp.Capabilities = []string{"acp", mcpCapability, "transcript_mirror"}
		if hello.EnvMeta[reattachOffer] == "1" && historyFrom(r.Context()) == "" {
			wp.Capabilities = append(wp.Capabilities, reattachOffer)
			wp.OfflineCancelMS = g.cfg.OfflineCancelDuration().Milliseconds()
		}
	}
	if hello.Transcripts != nil {
		wp.Transcripts = ts.welcome()
	}
	welcome, _ := proto.NewEnvelope(proto.FrameWelcome, 0, env.Seq, "", wp)
	wb, _ := json.Marshal(welcome)
	if err := conn.WriteMessage(websocket.TextMessage, wb); err != nil {
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseNormal)
		os.RemoveAll(sessRoot)
		conn.Close()
		return
	}

	// Drain the pre-spawn frames sent right after the welcome: the project
	// bundle and tools briefly, and every transcript upload the welcome
	// asked for (dev-docs/spec.md §7.4).
	var lost, setupErr error
	for other := 0; other < 4; {
		wait := 2 * time.Second
		if ts.pendingLeft() > 0 {
			wait = 60 * time.Second
		}
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		_, mraw, err := conn.ReadMessage()
		if err != nil {
			// A client gone before its session started cannot reattach
			// to it: release the account now instead of lingering.
			var ne net.Error
			if !errors.As(err, &ne) || !ne.Timeout() || ts.pendingLeft() > 0 {
				lost = err
			}
			break
		}
		var menv proto.Envelope
		if json.Unmarshal(mraw, &menv) != nil {
			continue
		}
		if menv.Type != proto.FrameTranscriptUpload {
			other++
		}
		switch menv.Type {
		case proto.FrameSyncBundle:
			var sb proto.SyncBundlePayload
			if json.Unmarshal(menv.Payload, &sb) == nil {
				syncBundle = &sb
			}
		case proto.FrameMCPToolsSync:
			if useACPTools {
				if provider != nil || menv.V != proto.Version {
					setupErr = errors.New("duplicate or invalid ACP tool registration")
					break
				}
				provider, initialTools, setupErr = discoverTools(conn, menv.Payload)
				break
			}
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
			badUpload = ts.upload(&tu)
		}
		if badUpload != nil || setupErr != nil {
			break
		}
		if syncBundle != nil && initialTools != nil && ts.pendingLeft() == 0 {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	if lost != nil {
		log.Printf("session %s: user %s: client left before launch: %v", sessID, principal.UserID, lost)
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseNormal)
		os.RemoveAll(sessRoot)
		conn.Close()
		return
	}
	if badUpload != nil {
		log.Printf("session %s: user %s: rejected transcript upload: %v", sessID, principal.UserID, badUpload)
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseNormal)
		os.RemoveAll(sessRoot)
		writeErrAndClose(conn, errCodeBadRequest, badUpload.Error())
		return
	}

	if useACPTools && (setupErr != nil || provider == nil || syncBundle == nil || ts.pendingLeft() > 0) {
		if setupErr == nil {
			setupErr = errors.New("incomplete ACP tool setup")
		}
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseNormal)
		os.RemoveAll(sessRoot)
		writeErrAndClose(conn, errCodeBadRequest, setupErr.Error())
		return
	}
	sess, err := g.startSession(historyFrom(r.Context()), mustAsk(r.Context()), sessID, principal.UserID, hello, lease, view, sessRoot, shadowDir, accountHome, stageDir, syncBundle, initialTools, ts, provider)
	if err != nil {
		_ = g.cp.ReleaseLease(context.Background(), lease.LeaseID, controlplane.ReleaseError)
		os.RemoveAll(sessRoot)
		writeErrAndClose(conn, "sandbox", err.Error())
		return
	}

	g.mu.Lock()
	// One session per kept history: a second one dialled at the same time
	// would race for the folder.
	if sess.keep != "" && g.keepers[sess.keep] != nil {
		g.mu.Unlock()
		sess.keep = ""
		sess.Shutdown(controlplane.ReleaseNormal)
		writeErrAndClose(conn, "internal", "this workspace already has a session")
		return
	}
	g.sessions[sessID] = sess
	if sess.keep != "" {
		g.keepers[sess.keep] = sess
	}
	g.mu.Unlock()
	g.recordStart(sess, hello.Cwd)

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
	user        *userhome.Profile // the user's own settings and skills
	id          string
	userID      string
	agent       string
	model       string
	shadowDir   string
	accountHome string
	stageDir    string
	sessRoot    string
	// view is where the dirs above appear to the CLI, and so to the model
	// and the client: every path sent out goes through view.Path.
	view  sandbox.View
	lease *controlplane.AccountLease
	gw    *Gateway

	mode         proto.Mode
	cmd          *exec.Cmd
	ptmx         *os.File
	acpIn        io.WriteCloser    // mode "acp": the agent's stdin
	acpInMu      sync.Mutex        // one message per write
	acpPolicy    *acp.ServerPolicy // mode "acp": filter for editor messages
	acpFresh     bool              // mode "acp": withdraw session history and sign-in
	acpModes     *acp.Modes        // mode "acp": set when the edit hook follows the permission mode
	native       *nativeControl
	codex        *acp.CodexBridge // mode "acp" with codex: ACP <-> app-server
	acpReadDone  chan struct{}    // closed once the agent's stdout is drained
	bridge       *shim.Bridge
	mcp          *mcpProvider // only when the ACP web socket negotiated local tools
	re           *reattach    // only when the worker with those tools may come back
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
	startedAt   time.Time
	endNote     string        // why it ended, when not its own doing (controlplane.End*)
	procDone    chan struct{} // closed once cmd.Wait has returned
	finished    chan struct{} // closed once Shutdown gave everything back
	held        bool          // see hold
	detachedAt  time.Time     // when the last client left

	ts          *transcripts  // transcript sync
	firstAttach chan struct{} // closed by the first Attach
	attachOnce  sync.Once

	// keep, when set, is where this workspace session's history is kept;
	// historyDir is the CLI's folder of it, closed historySaved says saved.
	keep, historyDir string
	historySaved     chan struct{}

	creds *sandbox.CredentialWatch // nil until the account home is seeded
	meter *usage.Meter             // nil until the account home is seeded
}

func (g *Gateway) startSession(
	keep string, ask bool, id, userID string,
	hello proto.HelloPayload,
	lease *controlplane.AccountLease,
	view sandbox.View,
	sessRoot, shadowDir, accountHome, stageDir string,
	syncBundle *proto.SyncBundlePayload,
	initialTools []proto.MCPToolDef,
	ts *transcripts,
	provider *mcpProvider,
) (*Session, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		keep:         keep,
		historySaved: make(chan struct{}),
		id:           id,
		userID:       userID,
		agent:        hello.Agent,
		model:        hello.Model,
		mode:         hello.Mode,
		mcp:          provider,
		shadowDir:    shadowDir,
		accountHome:  accountHome,
		stageDir:     stageDir,
		sessRoot:     sessRoot,
		view:         view,
		lease:        lease,
		gw:           g,
		spool:        NewSpool(g.cfg.SpoolBytes),
		ctx:          ctx,
		cancel:       cancel,
		clipWaiters:  map[string]chan shim.ClipResult{},
		ts:           ts,
		firstAttach:  make(chan struct{}),
		startedAt:    time.Now(),
		finished:     make(chan struct{}),
	}
	if provider != nil && keep == "" && hello.EnvMeta[reattachOffer] == "1" {
		s.re = newReattach()
	}

	if hello.Mode == proto.ModeACP && drivers.IsNativeACP(hello.Agent) {
		s.native = &nativeControl{pending: map[string]shim.Call{}}
	}
	var err error
	if s.user, err = g.userProfile(userID, hello); err != nil {
		cancel()
		return nil, err
	}
	if ask {
		s.user.AlwaysAsk(hello.Agent)
	}
	seedDir := lease.ConfigDir
	if s.native != nil {
		// Neither adapter may inherit packages, credentials from other providers,
		// hooks or model endpoint overrides from an account directory.
		if err := nativeAccount(lease); err != nil {
			cancel()
			return nil, err
		}
		seedDir = ""
	}
	if err := sandbox.SeedAccountHome(accountHome, view.Path(shadowDir), seedDir, hello.Agent, lease.Credentials, lease.Env, leaseDevice(lease)); err != nil {
		cancel()
		return nil, err
	}
	if !controlplane.IsAPIKeyMethod(lease.Method) {
		s.creds = sandbox.WatchCredentials(accountHome, hello.Agent, lease.Credentials)
	}

	// The project's recent sessions, where the harness resumes them from.
	historyDir := filepath.Join(accountHome, ".claude", "projects", encodeShadowProject(view.Path(shadowDir)))
	switch hello.Agent {
	case "codex":
		historyDir = filepath.Join(accountHome, ".codex", "sessions")
	case "pi", "omp":
		folder := "--" + strings.ReplaceAll(strings.TrimPrefix(view.Path(shadowDir), "/"), "/", "-") + "--"
		historyDir = filepath.Join(accountHome, "."+hello.Agent, "agent", "sessions", folder)
	}
	if err := ts.mount(historyDir); err != nil {
		cancel()
		return nil, fmt.Errorf("transcripts: %w", err)
	}
	s.historyDir = historyDir
	if err := s.restoreHistory(); err != nil {
		cancel()
		return nil, fmt.Errorf("kept history: %w", err)
	}
	// Under ts.mu, so a background upload lands either before the meter's
	// first pass (taken as counted) or through Exclude, never in between.
	ts.mu.Lock()
	s.startMeter()
	ts.meter = s.meter
	ts.mu.Unlock()

	initialTools = s.user.Offer(initialTools)
	br, err := shim.NewBridge(initialTools, s.onMCPCall, s.onMCPDrop, s.onClipReq)
	if err != nil {
		cancel()
		return nil, err
	}
	s.bridge = br

	shimBinDir, err := sandbox.PrepareShadow(shadowDir, view.Path(shadowDir), hello.Cwd, hello.Agent, g.selfExe, br.ClipFile(), syncBundle, s.user)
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
	netw := sandbox.Network{SelfExe: g.selfExe, EgressSocket: egressSock, View: view}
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
	if hello.Mode == proto.ModeACP {
		drv = g.acpDriver(hello.Agent)
	}
	if cd, ok := drv.(*drivers.ClaudeDriver); ok {
		cd.ACPBinary = g.cfg.ACPBinaries["claude"]
	}
	var safeSettings map[string]any
	if syncBundle != nil {
		safeSettings = syncBundle.SafeSettings
	}
	// Over ACP the id only says what to mount: session/load opens it.
	resumeID := hello.ResumeID
	if hello.Mode == proto.ModeACP {
		resumeID = ""
	}
	var editHook []string
	if !ask {
		editHook = append([]string{g.selfExe}, br.EditHookArgs()...)
	}
	spec, err := drv.Prepare(drivers.PrepareInput{
		EditHook:       editHook,
		ShadowDir:      shadowDir,
		ShadowView:     view.Path(shadowDir),
		AccountHome:    accountHome,
		MCPCommand:     append([]string{g.selfExe}, br.MCPArgs()...),
		RemoteTools:    mcpToolNames(initialTools),
		Model:          hello.Model,
		ResumeID:       resumeID,
		Mode:           hello.Mode,
		SafeSettings:   safeSettings,
		UserSettings:   s.user.Settings,
		PermissionMode: s.user.Mode,
		IsRoot:         os.Geteuid() == 0,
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
	// What the CLI wrote last, before the client hears it exited.
	s.tailPass()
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

	// A CLI can exit before its client is attached. Shutting down then would
	// drop a client that never saw the session end: let it attach first, so
	// the spooled output and the close frame reach it.
	select {
	case <-s.firstAttach:
	case <-s.ctx.Done():
	case <-time.After(10 * time.Second):
	}

	env, _ := proto.NewEnvelope(proto.FrameClose, 0, 0, "", map[string]any{
		"reason":    "process_exited",
		"exit_code": code,
	})
	s.emit(env)
	s.hold()
	s.Shutdown(controlplane.ReleaseNormal)
}

// onTapEvent cools an account down when the tap saw it rate limited. The
// session goes on using the account, so it keeps its lease.
// Usage is metered from the CLI's own files (meter.go), not the tap.
func (s *Session) onTapEvent(ev drivers.TapEvent) {
	if ev.RateLimited {
		if err := s.gw.cp.CoolDown(context.Background(), s.lease.AccountID, ev.ResetsAt); err != nil {
			log.Printf("session %s: cool account %s down: %v", s.id, s.lease.AccountID, err)
		}
	}
}

// tailTranscriptsLoop syncs the harness's transcripts every 400ms, from
// the first attach on, so a catch-up larger than the spool reaches the
// client.
func (s *Session) tailTranscriptsLoop() {
	select {
	case <-s.firstAttach:
	case <-s.ctx.Done():
		return
	}
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.tailPass()
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// userProfile reads the user's home for one session.
func (g *Gateway) userProfile(userID string, hello proto.HelloPayload) (*userhome.Profile, error) {
	if g.homes == nil {
		return &userhome.Profile{}, nil
	}
	home, err := g.homes.For(userID)
	if err != nil {
		return nil, err
	}
	p, err := home.Load(hello.Agent)
	if err != nil {
		return nil, fmt.Errorf("your agent settings: %w", err)
	}
	for _, n := range p.Notes {
		log.Printf("session of %s: user settings for %s: %s", userID, hello.Agent, n)
	}
	return p, nil
}

// Homes returns the users' homes, or nil without a data_dir.
func (g *Gateway) Homes() *userhome.Store { return g.homes }

func (s *Session) onMCPCall(c shim.Call) {
	if c.Name == userhome.SkillTool {
		text, err := s.user.ReadSkill(c.Arguments)
		if err != nil {
			_ = s.bridge.Answer(mcpFailure(c.ID, err.Error()))
			return
		}
		content, _ := json.Marshal([]map[string]string{{"type": "text", "text": text}})
		_ = s.bridge.Answer(shim.Result{ID: c.ID, Content: content})
		return
	}
	if s.native != nil && !s.user.YOLO() && !slices.Contains(drivers.RemoteReadOnlyTools, c.Name) && !slices.Contains([]string{"read", "find", "grep", "ls"}, c.Name) {
		s.askNative(c)
		return
	}
	s.dispatchTool(c)
}
func (s *Session) dispatchTool(c shim.Call) {
	if s.mcp != nil {
		s.sendMCP(c)
		return
	}
	s.sendControl(proto.FrameMCPCall, c.ID, proto.MCPCallPayload{
		CallID:    c.ID,
		Name:      c.Name,
		Arguments: c.Arguments,
	})
}

func (s *Session) onMCPDrop(callID string) {
	if n := s.native; n != nil {
		n.mu.Lock()
		for id, c := range n.pending {
			if c.ID == callID {
				delete(n.pending, id)
			}
		}
		n.mu.Unlock()
	}
	if s.mcp != nil {
		s.cancelMCP(callID)
		return
	}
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
	s.emitLocked(env)
}

// emitLocked is emit with s.writeMu held. It returns the frame's number.
func (s *Session) emitLocked(env proto.Envelope) uint64 {
	seq, raw, err := s.spool.Append(env)
	if err != nil {
		return 0
	}
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	if c != nil {
		s.writeLocked(c, raw)
	}
	return seq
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
		held := s.held
		s.mu.Unlock()
		s.writeMu.Unlock()
		if held {
			s.sendTail(conn, lastServerSeq)
			return
		}
		writeErrAndClose(conn, "gone", "session closed")
		return
	}
	// A new session replays from 0 too: the CLI starts before the first
	// Attach, and what it printed in between is only in the spool.
	replay, ok := s.spool.ReplaySince(lastServerSeq)
	if s.re != nil && resumed && !ok {
		// A conversation with a hole in it is worse than one that is loaded
		// again from its history.
		s.mu.Unlock()
		s.writeMu.Unlock()
		writeErrAndClose(conn, "gone", "part of the session's output is gone")
		s.Shutdown(controlplane.ReleaseNormal)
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
	s.detachedAt = time.Time{}
	var welcome []byte
	if s.re != nil {
		if s.re.offline != nil {
			s.re.offline.Stop()
		}
		s.re.mu.Lock()
		s.re.away = false
		ended := s.re.ending || s.exited
		s.re.mu.Unlock()
		welcome = s.resumedWelcome(ended)
	} else {
		env, _ := proto.NewEnvelope(proto.FrameWelcome, 0, 0, "", proto.WelcomePayload{
			SessionID: s.id,
			Agent:     s.agent,
			Mode:      s.mode,
			ShadowCwd: s.view.Path(s.shadowDir),
			Resumed:   true,
			Gap:       !ok,
		})
		welcome, _ = json.Marshal(env)
	}
	s.mu.Unlock()
	s.attachOnce.Do(func() { close(s.firstAttach) })

	if resumed {
		s.writeLocked(conn, welcome)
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

	var ack chan struct{}
	if s.re != nil {
		ack = make(chan struct{}, 1)
		defer close(ack)
		go s.ackLoop(conn, ack)
	}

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
		if s.re == nil {
			s.handleClientFrame(env)
			continue
		}
		s.re.in.Lock()
		if s.take(conn, &env) {
			if env.Seq > 0 {
				select {
				case ack <- struct{}{}:
				default:
				}
			}
			s.handleClientFrame(env)
		}
		s.re.in.Unlock()
	}

	if s.keep != "" {
		s.Shutdown(controlplane.ReleaseNormal)
		return
	}

	// A worker that did not offer to come back cannot take its tools to a
	// new socket: the session ends with it.
	if s.mcp != nil && s.re == nil {
		s.Shutdown(controlplane.ReleaseNormal)
		return
	}

	// Detach & start idle hibernation linger timer.
	s.mu.Lock()
	if s.conn == conn {
		s.conn = nil
		s.detachedAt = time.Now()
		if !s.closed && !s.exited {
			if s.re != nil {
				s.re.offline = time.AfterFunc(s.gw.cfg.OfflineCancelDuration(), s.cancelOffline)
			}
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
		if env.ID == mcpLane {
			if s.mcp != nil && env.V == proto.Version {
				s.answerMCP(env.Payload)
			}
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
		if fwd != nil && (s.re == nil || s.re.fromClient(fwd)) {
			s.toAgent(fwd)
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
		if s.mcp != nil {
			return
		}
		var p struct {
			Tools []proto.MCPToolDef `json:"tools"`
		}
		if json.Unmarshal(env.Payload, &p) == nil {
			_ = s.bridge.UpdateTools(s.user.Offer(p.Tools))
		}

	case proto.FrameMCPResult:
		if s.mcp != nil {
			return
		}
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
					"remote_path": s.view.Path(dst),
				})
			}
		}

	case proto.FrameTranscriptUpload:
		// A background upload (welcome.transcripts.later): a bad one is
		// dropped, the session goes on.
		var tu proto.TranscriptUploadPayload
		if s.ts == nil || json.Unmarshal(env.Payload, &tu) != nil {
			return
		}
		if err := s.ts.upload(&tu); err != nil {
			log.Printf("session %s: transcript upload: %v", s.id, err)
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
	exited, exitCode, note := s.exited, s.exitCode, s.endNote
	s.mu.Unlock()
	s.recordEnd(reason, exited, exitCode, note)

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
	if s.re != nil {
		s.re.mu.Lock()
		s.re.ending = true
		s.re.mu.Unlock()
	}
	finish := func() {
		defer close(s.finished)
		// The CLI may rewrite its credentials while exiting: store them only
		// once it is gone, and keep the lease (the account slot) until then.
		if s.procDone != nil {
			select {
			case <-s.procDone:
			case <-time.After(5 * time.Second):
			}
		}
		s.writeBackCredentials()
		// A CLI stopped by a shutdown wrote its last lines: archive them
		// before the session directory goes.
		s.tailPass()
		s.meterPass()
		if s.lease != nil {
			_ = s.gw.cp.ReleaseLease(context.Background(), s.lease.LeaseID, reason)
			if !controlplane.IsAPIKeyMethod(s.lease.Method) {
				s.gw.quotaAfterUse(s.lease.AccountID, s.agent)
			}
		}
		s.saveHistory()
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
