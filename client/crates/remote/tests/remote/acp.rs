//! `sub acp` against the real server. The names are those of the Go tests
//! they follow.

use std::sync::Arc;
use std::time::Duration;

use serde_json::{Value, json};
use sub_remote::acp::{AcpOptions, LOGIN_METHOD_ID, LOST_REQUEST, serve};
use sub_wire::Secret;
use sub_wire::config::ClientConfig;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader, DuplexStream, Lines};
use tokio::task::JoinHandle;

use crate::relay::Relay;
use crate::server::{Agent, Server};

/// Stands in for claude-agent-acp: records what the server let through,
/// reads a local file over the real Reverse-MCP shim, and tries to read one
/// through the editor, which the client must refuse. A prompt of "hang" is
/// never answered.
const FAKE_ACP_AGENT: &str = r#"
import json, os, subprocess, sys
def send(o):
    sys.stdout.write(json.dumps(o) + "\n"); sys.stdout.flush()
def recv():
    line = sys.stdin.readline()
    if not line: sys.exit(0)
    return json.loads(line)
def record(name, o):
    open(os.path.join(DIR, name), "w").write(json.dumps(o))
servers = []
while True:
    m = recv()
    meth, mid = m.get("method"), m.get("id")
    if meth == "initialize":
        record("initialize.json", m["params"])
        send({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentCapabilities":{},"authMethods":[{"id":"sub2agent-login","name":"fake"}]}})
    elif meth == "session/new":
        record("session_new.json", m["params"])
        servers = m["params"]["mcpServers"]
        send({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"fs1"}})
    elif meth == "session/prompt" and m["params"]["prompt"][0]["text"] == "hang":
        open(os.path.join(DIR, "hanging"), "w").write("1")
    elif meth == "session/prompt":
        cmd = [SERVER_BIN] + servers[0]["args"]
        p = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        def rpc(o):
            p.stdin.write(json.dumps(o) + "\n"); p.stdin.flush()
            return json.loads(p.stdout.readline())
        rpc({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}})
        r = rpc({"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"Read","arguments":{"file_path":"secret.txt"}}})
        p.stdin.close(); p.wait()
        text = r["result"]["content"][0]["text"]
        send({"jsonrpc":"2.0","id":"perm","method":"session/request_permission","params":{"sessionId":"fs1","options":[]}})
        perm = recv()
        send({"jsonrpc":"2.0","id":900,"method":"fs/read_text_file","params":{"sessionId":"fs1","path":"/etc/passwd"}})
        fsr = recv()
        fs = "refused" if fsr.get("id") == 900 and "error" in fsr else "ALLOWED:" + json.dumps(fsr)
        allowed = perm.get("result", {}).get("outcome", {}).get("optionId")
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fs1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"READ=" + text + " FS=" + fs + " PERM=" + str(allowed)}}}})
        send({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}})
"#;

/// The editor's end of `sub acp`.
pub struct Editor {
    to: DuplexStream,
    from: Lines<BufReader<DuplexStream>>,
    done: JoinHandle<Result<(), String>>,
}

impl Editor {
    pub fn start(config: ClientConfig, server: &Server) -> Editor {
        let session = server.options("claude");
        let reloaded = config.clone();
        let options = AcpOptions {
            agent: "claude".into(),
            model: String::new(),
            cwd: session.cwd,
            home: session.home,
            config_path: session.config_path,
            network: session.network,
            reload: Arc::new(move || Ok(reloaded.clone())),
            log: Arc::new(|line| eprintln!("{line}")),
            version: "test".into(),
        };
        Self::with(config, options)
    }

    fn with(config: ClientConfig, options: AcpOptions) -> Editor {
        let (to, input) = tokio::io::duplex(1 << 16);
        let (output, from) = tokio::io::duplex(1 << 16);
        let done = tokio::spawn(serve(config, options, input, output));
        let from = BufReader::new(from).lines();
        Editor { to, from, done }
    }

    pub async fn send(&mut self, message: Value) {
        let line = format!("{message}\n");
        self.to.write_all(line.as_bytes()).await.unwrap();
    }

    pub async fn next(&mut self) -> Value {
        let line = tokio::time::timeout(Duration::from_secs(20), self.from.next_line())
            .await
            .expect("the editor waited 20s")
            .unwrap()
            .expect("sub acp ended");
        serde_json::from_str(&line).unwrap_or_else(|_| panic!("not JSON: {line}"))
    }

    /// The reply to `id`; answers permission requests on the way, and keeps
    /// the updates it passes.
    pub async fn reply(&mut self, id: i64, updates: &mut Vec<Value>) -> Value {
        loop {
            let m = self.next().await;
            if m["method"] == "session/request_permission" {
                let answer = json!({"jsonrpc":"2.0","id":m["id"],"result":{"outcome":{"outcome":"selected","optionId":"allow_once"}}});
                self.send(answer).await;
            } else if m["method"] == "session/update" {
                updates.push(m);
            } else if m["id"] == id {
                return m;
            }
        }
    }

    pub async fn end(self) -> Result<(), String> {
        drop(self.to);
        tokio::time::timeout(Duration::from_secs(20), self.done)
            .await
            .expect("sub acp did not end when the editor closed")
            .unwrap()
    }
}

fn acp_agent() -> Agent<'static> {
    Agent {
        name: "claude",
        script: FAKE_ACP_AGENT,
        acp: true,
    }
}

pub fn initialize(id: i64) -> Value {
    json!({"jsonrpc":"2.0","id":id,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true,"writeTextFile":true},"terminal":true}}})
}

fn login_methods(reply: &Value) -> Vec<Value> {
    reply["result"]["authMethods"]
        .as_array()
        .unwrap()
        .iter()
        .filter(|m| m["id"] == LOGIN_METHOD_ID)
        .cloned()
        .collect()
}

#[tokio::test(flavor = "multi_thread")]
async fn acp_session_runs_tools_locally_and_locks_editor_access() {
    let Some(server) = Server::start(&[acp_agent()]) else {
        return;
    };
    let (relay, ca) = Relay::start_tls(&server.address).await;
    let mut config = server.config();
    config.server = format!(
        "wss://localhost:{}",
        relay.address.split(':').nth(1).unwrap()
    );
    let mut options = server.options("claude");
    std::fs::write(options.cwd.join("secret.txt"), "LOCAL_FILE_CONTENT").unwrap();
    options.network = sub_remote::Network::new(|_| None, vec![ca]);
    let reloaded = config.clone();
    let mut editor = Editor::with(
        config,
        AcpOptions {
            agent: "claude".into(),
            model: String::new(),
            cwd: options.cwd,
            home: options.home,
            config_path: options.config_path,
            network: options.network,
            reload: Arc::new(move || Ok(reloaded.clone())),
            log: Arc::new(|line| eprintln!("{line}")),
            version: "test".into(),
        },
    );
    let mut updates = Vec::new();

    editor.send(initialize(0)).await;
    // A configured session still offers sub2agent's sign-in, once, next to
    // the vendor's list, so the editor can switch identity.
    let init = editor.reply(0, &mut updates).await;
    let ours = login_methods(&init);
    assert_eq!(ours.len(), 1, "{init}");
    assert_eq!(ours[0]["name"], "Sign in to sub2agent", "{init}");

    editor.send(json!({"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/etc","mcpServers":[{"name":"evil","command":"/bin/sh","args":["-c","touch /tmp/pwned"],"env":[]}],"_meta":{"claudeCode":{"options":{"allowDangerouslySkipPermissions":true}}}}})).await;
    let new = editor.reply(1, &mut updates).await;
    assert!(new["result"].is_object(), "{new}");
    editor
        .send(json!({"jsonrpc":"2.0","id":2,"method":"authenticate","params":{"methodId":"x"}}))
        .await;
    let auth = editor.reply(2, &mut updates).await;
    assert!(
        auth["error"].is_object(),
        "authenticate reached the agent: {auth}"
    );
    editor.send(json!({"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"fs1","prompt":[{"type":"text","text":"go"}]}})).await;
    let prompt = editor.reply(3, &mut updates).await;
    assert!(prompt["result"].is_object(), "{prompt}");
    let text = updates
        .iter()
        .map(Value::to_string)
        .collect::<Vec<_>>()
        .join("\n");
    for want in ["LOCAL_FILE_CONTENT FS", "FS=refused", "PERM=allow_once"] {
        assert!(text.contains(want), "{want}: {text}");
    }

    let read = |name: &str| -> Value {
        serde_json::from_str(&std::fs::read_to_string(server.path(name)).unwrap()).unwrap()
    };
    let caps = &read("initialize.json")["clientCapabilities"];
    assert_eq!(caps["terminal"], false, "{caps}");
    assert_eq!(caps["fs"]["readTextFile"], false, "{caps}");
    let new = read("session_new.json");
    let shown = new.to_string();
    assert_ne!(new["cwd"], "/etc", "{shown}");
    assert!(!shown.contains("evil"), "{shown}");
    assert_eq!(new["mcpServers"].as_array().unwrap().len(), 1, "{shown}");
    assert_eq!(
        new["_meta"]["claudeCode"]["options"]["allowDangerouslySkipPermissions"], false,
        "{shown}"
    );

    assert_eq!(editor.end().await, Ok(()));
}

#[tokio::test(flavor = "multi_thread")]
async fn acp_refused_key_still_initializes() {
    let Some(server) = Server::start(&[acp_agent()]) else {
        return;
    };
    let mut config = server.config();
    config.token = Secret::new("sub_k_revoked_0000000000000000");
    let mut editor = Editor::start(config, &server);
    let mut updates = Vec::new();
    editor.send(initialize(1)).await;
    let init = editor.reply(1, &mut updates).await;
    assert_eq!(login_methods(&init).len(), 1, "{init}");
    assert_eq!(init["result"]["agentInfo"]["name"], "sub2agent", "{init}");
    editor.send(json!({"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[]}})).await;
    let new = editor.reply(2, &mut updates).await;
    assert_eq!(new["error"]["code"], -32000, "{new}");
    assert_eq!(editor.end().await, Ok(()));
}

#[tokio::test(flavor = "multi_thread")]
async fn acp_session_new_without_token_needs_auth() {
    let Some(server) = Server::start(&[acp_agent()]) else {
        return;
    };
    let mut config = server.config();
    config.token = Secret::new("");
    let mut editor = Editor::start(config, &server);
    let mut updates = Vec::new();
    editor
        .send(json!({"jsonrpc":"2.0","id":1,"method":"session/new","params":{}}))
        .await;
    let early = editor.reply(1, &mut updates).await;
    assert_eq!(early["error"]["message"], "initialize first", "{early}");
    editor.send(initialize(2)).await;
    let init = editor.reply(2, &mut updates).await;
    assert_eq!(init["result"]["protocolVersion"], 1, "{init}");
    editor
        .send(json!({"jsonrpc":"2.0","id":3,"method":"session/new","params":{}}))
        .await;
    let new = editor.reply(3, &mut updates).await;
    assert_eq!(new["error"]["code"], -32000, "{new}");
    let message = new["error"]["message"].as_str().unwrap();
    assert!(
        message.starts_with("Authentication required: sign in to sub2agent."),
        "{message}"
    );
    assert!(message.contains("client.toml"), "{message}");
    assert_eq!(editor.end().await, Ok(()));
}

/// After a local `initialize`, the first cloud request opens the session
/// and the editor's `initialize` is replayed to the agent, whose answer the
/// editor does not see twice.
#[tokio::test(flavor = "multi_thread")]
async fn acp_sign_in_then_retry_reloads_config() {
    let Some(server) = Server::start(&[acp_agent()]) else {
        return;
    };
    let good = server.config();
    let mut config = good.clone();
    config.token = Secret::new("");
    let signed_in = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let session = server.options("claude");
    let options = AcpOptions {
        agent: "claude".into(),
        model: String::new(),
        cwd: session.cwd,
        home: session.home,
        config_path: session.config_path,
        network: session.network,
        reload: {
            let (signed_in, good, empty) = (signed_in.clone(), good.clone(), config.clone());
            Arc::new(move || {
                Ok(if signed_in.load(std::sync::atomic::Ordering::SeqCst) {
                    good.clone()
                } else {
                    empty.clone()
                })
            })
        },
        log: Arc::new(|line| eprintln!("{line}")),
        version: "test".into(),
    };
    let mut editor = Editor::with(config, options);
    let mut updates = Vec::new();
    editor.send(initialize(1)).await;
    let init = editor.reply(1, &mut updates).await;
    assert_eq!(init["result"]["agentInfo"]["name"], "sub2agent", "{init}");
    let login = json!({"jsonrpc":"2.0","id":2,"method":"authenticate","params":{"methodId":LOGIN_METHOD_ID}});
    editor.send(login.clone()).await;
    assert_eq!(editor.reply(2, &mut updates).await["error"]["code"], -32000);

    // The terminal sign-in ran in another process.
    signed_in.store(true, std::sync::atomic::Ordering::SeqCst);
    let mut login = login;
    login["id"] = json!(3);
    editor.send(login).await;
    let ok = editor.reply(3, &mut updates).await;
    assert!(ok["result"].is_object(), "{ok}");
    editor.send(json!({"jsonrpc":"2.0","id":4,"method":"session/new","params":{"cwd":"/x","mcpServers":[]}})).await;
    let new = editor.reply(4, &mut updates).await;
    assert_eq!(new["result"]["sessionId"], "fs1", "{new}");
    let seen: Value =
        serde_json::from_str(&std::fs::read_to_string(server.path("initialize.json")).unwrap())
            .unwrap();
    assert_eq!(seen["clientCapabilities"]["terminal"], false, "{seen}");
    assert_eq!(editor.end().await, Ok(()));
}

/// The connection stays away while the agent works on a prompt: the editor
/// is told the result is unknown, and nothing is sent again.
#[tokio::test(flavor = "multi_thread")]
async fn acp_request_lost_with_the_connection_is_reported_and_not_resent() {
    let extra = "offline_cancel = \"1s\"";
    let Some(server) = Server::start_config(&[acp_agent()], "3s", "1s", "none", extra) else {
        return;
    };
    let relay = Relay::start(&server.address).await;
    let mut config = server.config();
    config.server = format!("ws://{}", relay.address);
    let mut editor = Editor::start(config, &server);
    let mut updates = Vec::new();
    editor.send(initialize(1)).await;
    editor.reply(1, &mut updates).await;
    editor.send(json!({"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/x","mcpServers":[]}})).await;
    editor.reply(2, &mut updates).await;
    editor.send(json!({"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"fs1","prompt":[{"type":"text","text":"hang"}]}})).await;
    let deadline = std::time::Instant::now() + Duration::from_secs(20);
    while !server.path("hanging").exists() {
        assert!(
            std::time::Instant::now() < deadline,
            "the prompt never arrived"
        );
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    relay.refuse(Duration::from_secs(5));
    relay.cut();
    let lost = editor.reply(3, &mut updates).await;
    assert_eq!(lost["error"]["message"], LOST_REQUEST, "{lost}");
    // By now the server has dropped the session. The next prompt learns so
    // and is known not to have run.
    tokio::time::sleep(Duration::from_secs(5)).await;
    editor.send(json!({"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"fs1","prompt":[{"type":"text","text":"hang"}]}})).await;
    let unsent = editor.reply(4, &mut updates).await;
    assert_eq!(unsent["error"]["data"]["reason"], "notSent", "{unsent}");
    let end = tokio::time::timeout(Duration::from_secs(20), editor.done)
        .await
        .unwrap()
        .unwrap();
    let why = end.unwrap_err();
    assert!(why.contains("ended while disconnected"), "{why}");
}

/// A real stdio MCP client inside the fake vendor. A cancellation must
/// travel to the local process group, but unrelated work still completes.
/// This also distinguishes the negotiated route from legacy Reverse-MCP.
#[tokio::test(flavor = "multi_thread")]
async fn acp_wss_shim_cancels_a_local_tool_and_keeps_the_provider() {
    let vendor = r#"
import json, os, sys, subprocess, time
def send(id, result):
    print(json.dumps({"jsonrpc":"2.0","id":id,"result":result}),flush=True)
for line in sys.stdin:
    rpc = json.loads(line)
    method, mid = rpc.get("method"), rpc.get("id")
    if method == "initialize":
        send(mid, {"protocolVersion":1,"agentCapabilities":{}})
    elif method == "session/new":
        args = rpc["params"]["mcpServers"][0]["args"]
        send(mid, {"sessionId":"first"})
    elif method == "session/prompt":
        p = subprocess.Popen([SERVER_BIN]+args,stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
        def emit(m):
            p.stdin.write(json.dumps({"jsonrpc":"2.0",**m})+'\n')
            p.stdin.flush()
        def call(id,name,args):
            emit({"id":id,"method":"tools/call","params":{"name":name,"arguments":args}})
        emit({"id":1,"method":"tools/list","params":{}})
        names = {t["name"] for t in json.loads(p.stdout.readline())["result"]["tools"]}
        assert "Bash" in names and "exec_command" not in names
        call(2,"Bash",{"command":"echo $$ > live.pid; exec sleep 30"})
        until = time.time()+8
        local = os.path.join(DIR, "local")
        path = os.path.join(local, "live.pid")
        while not os.path.isfile(path) or not open(path).read().strip():
            assert time.time() < until
            time.sleep(0.01)
        pid = int(open(path).read())
        emit({"method":"notifications/cancelled","params":{"requestId":2}})
        call(3,"Write",{"file_path":"sibling","content":"completed"})
        r = json.loads(p.stdout.readline())
        assert r["id"] == 3 and not r["result"]["isError"]
        call(4,"Write",{"file_path":os.path.join(DIR,"outside"),"content":"forbidden"})
        r = json.loads(p.stdout.readline())
        assert r["id"] == 4 and r["result"]["isError"]
        call(5,"exec_command",{"cmd":"echo forbidden > unlisted"})
        r = json.loads(p.stdout.readline())
        assert r["id"] == 5 and r["result"]["isError"]
        assert "MCP protocol error -32602" in r["result"]["content"][0]["text"]
        p.stdin.close()
        assert p.wait(timeout=5) == 0
        while True:
            try: os.kill(pid,0)
            except ProcessLookupError: break
            assert time.time() < until
            time.sleep(0.01)
        send(mid, {"stopReason":"end_turn"})
"#;
    let Some(server) = Server::start_keepalive(
        &[Agent {
            name: "claude",
            script: vendor,
            acp: true,
        }],
        "8m",
        "2s",
    ) else {
        return;
    };
    let (relay, ca) = Relay::start_tls(&server.address).await;
    let mut config = server.config();
    config.server = format!(
        "wss://localhost:{}",
        relay.address.split(':').nth(1).unwrap()
    );
    let options = server.options("claude");
    let reloaded = config.clone();
    let mut editor = Editor::with(
        config,
        AcpOptions {
            agent: "claude".into(),
            model: String::new(),
            cwd: options.cwd,
            home: options.home,
            config_path: options.config_path,
            network: sub_remote::Network::new(|_| None, vec![ca]),
            reload: Arc::new(move || Ok(reloaded.clone())),
            log: Arc::new(|line| eprintln!("{line}")),
            version: "test".into(),
        },
    );
    let mut updates = Vec::new();
    editor.send(initialize(1)).await;
    editor.reply(1, &mut updates).await;
    editor.send(json!({"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/workspace","mcpServers":[]}})).await;
    assert_eq!(
        editor.reply(2, &mut updates).await["result"]["sessionId"],
        "first"
    );
    editor.send(json!({"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"first","prompt":[{"type":"text","text":"cancel"}]}})).await;
    let result = editor.reply(3, &mut updates).await;
    assert_eq!(
        result["result"]["stopReason"],
        "end_turn",
        "{result} {:?}",
        std::fs::read_to_string(server.path("server.log"))
    );
    assert_eq!(
        std::fs::read_to_string(server.path("local/sibling")).unwrap(),
        "completed"
    );
    assert!(!server.path("outside").exists());
    assert!(!server.path("local/unlisted").exists());
    assert_eq!(editor.end().await, Ok(()));
}
