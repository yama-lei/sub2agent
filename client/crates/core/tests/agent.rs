//! A [`Session`] driven by real agent subprocesses through `acp-client`.

#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::Arc;
use std::time::Duration;

use acp_client::{AgentCommand, AgentConnection, AgentEvent, ClientOptions, schema as acp};
use pretty_assertions::assert_eq;
use serde_json::{Value, json};
use sub_core::{BlockKind, Effect, Interaction, Phase, Session};
use tokio::sync::mpsc::UnboundedReceiver;

const TIMEOUT: Duration = Duration::from_secs(20);

/// Builds a test program and returns its path. Cargo offers the binaries of
/// other packages to a test in no other way.
fn build(args: &[&str]) -> PathBuf {
    let output = Command::new(env!("CARGO"))
        .args(["build", "--quiet", "--message-format=json"])
        .args(args)
        .current_dir(env!("CARGO_MANIFEST_DIR"))
        .output()
        .expect("run cargo");
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    String::from_utf8(output.stdout)
        .expect("UTF-8")
        .lines()
        .filter_map(|line| serde_json::from_str::<Value>(line).ok())
        .filter_map(|message| message["executable"].as_str().map(PathBuf::from))
        .next_back()
        .expect("executable")
}

/// What the app does: executes effects and feeds events, in one loop.
struct Client {
    connection: Arc<AgentConnection>,
    events: UnboundedReceiver<AgentEvent>,
    session: Session,
    dir: tempfile::TempDir,
}

impl Client {
    /// Starts `program` with `script` in a file, and no session yet.
    async fn connect(program: PathBuf, flag: &[&str], script: &str) -> Self {
        let dir = tempfile::tempdir().expect("temp dir");
        let file = dir.path().join("script");
        std::fs::write(&file, script).expect("write script");
        let mut args: Vec<String> = flag.iter().map(ToString::to_string).collect();
        args.push(file.display().to_string());
        let command = AgentCommand {
            command: program.display().to_string(),
            args,
            env: vec![(
                "SUB_MOCK_STATE".into(),
                dir.path().join("state").display().to_string(),
            )],
            env_remove: vec!["SUB_MOCK_SCENARIO".into(), "SUB_MOCK_TRACE".into()],
            cwd: Some(dir.path().to_path_buf()),
        };
        let options = ClientOptions {
            name: "sub-core-test".into(),
            title: None,
            version: "0".into(),
            terminal_auth: false,
        };
        let (connection, events) = AgentConnection::connect(command, &options)
            .await
            .expect("connect");
        Self {
            connection,
            events,
            session: Session::new(acp::SessionId::new("s1")),
            dir,
        }
    }

    /// A mock agent with the given scenario and a new session.
    async fn mock(scenario: Value) -> Self {
        let program = build(&["-p", "sub-mock-agent"]);
        let mut client = Self::connect(program, &["--scenario"], &scenario.to_string()).await;
        let response = client
            .connection
            .new_session(acp::NewSessionRequest::new(client.cwd()))
            .await
            .expect("session/new");
        client.session = Session::new(response.session_id);
        client
    }

    fn cwd(&self) -> &Path {
        self.dir.path()
    }

    fn run(&mut self, effects: Vec<Effect>) {
        for effect in effects {
            match effect {
                Effect::Shell(_) => panic!("nobody runs commands here"),
                Effect::Return(_) => panic!("every message is sent here"),
                Effect::Prompt(message) => {
                    let request =
                        acp::PromptRequest::new(self.session.session_id().clone(), message.content);
                    match self.connection.prompt(request) {
                        Ok(id) => self.session.prompt_sent(id),
                        Err(err) => self.session.prompt_failed(&err.to_string()),
                    }
                }
                Effect::Cancel => self
                    .connection
                    .cancel(self.session.session_id())
                    .expect("cancel"),
                Effect::AnswerPermission { id, outcome } => {
                    assert!(self.connection.respond_permission(id, outcome));
                }
                Effect::AnswerElicitation { id, response } => {
                    assert!(self.connection.respond_elicitation(id, response));
                }
            }
        }
    }

    fn submit(&mut self, text: &str) {
        let effects = self.session.submit(text.into());
        self.run(effects);
    }

    /// Runs the loop until the session satisfies `done`.
    async fn until(&mut self, done: impl Fn(&Session) -> bool) {
        while !done(&self.session) {
            let event = tokio::time::timeout(TIMEOUT, self.events.recv())
                .await
                .unwrap_or_else(|_| panic!("timed out in {:#?}", self.session))
                .expect("event");
            let effects = self.session.apply(event);
            self.run(effects);
        }
    }

    async fn until_idle(&mut self) {
        self.until(|session| session.phase() == Phase::Idle).await;
    }
}

fn outline(session: &Session) -> Vec<String> {
    session
        .blocks()
        .iter()
        .map(|block| match &block.kind {
            BlockKind::User(text) => format!("user: {text}"),
            BlockKind::Agent { text, .. } => format!("agent: {text}"),
            BlockKind::Thought { text, .. } => format!("thought: {text}"),
            BlockKind::Tool(tool) => format!("tool: {} {:?}", tool.title, tool.status),
            BlockKind::Plan(entries) => format!("plan: {}", entries.len()),
            BlockKind::Asked(asked) => format!("asked: {:?}", asked.outcome),
            BlockKind::Shell(shell) => format!("shell: {}", shell.command),
            BlockKind::Notice { level, text } => format!("{level:?}: {text}"),
        })
        .collect()
}

fn edit_turn() -> Value {
    let status = |status: &str| json!({"update": {"sessionUpdate": "tool_call_update", "toolCallId": "e", "status": status}});
    json!({"match": "edit", "steps": [
        {"update": {"sessionUpdate": "user_message_chunk",
                    "content": {"type": "text", "text": "{{prompt}}"}}},
        {"thought": "Let me think about this edit."},
        {"update": {"sessionUpdate": "tool_call", "toolCallId": "e",
                    "title": "Edit a.txt", "kind": "edit"}},
        {"permission": {"tool_call": {"toolCallId": "e"}, "on": {
            "allow_once": [status("completed"), {"text": "Edited the file."}],
            "reject_once": [status("failed"), {"text": "Left it alone."}],
            "cancelled": [status("failed")],
        }}},
    ]})
}

#[tokio::test(flavor = "multi_thread")]
async fn full_turn_with_permission() {
    let mut client = Client::mock(json!({"turns": [edit_turn()]})).await;
    for (option, status, text) in [
        ("allow_once", "Completed", "Edited the file."),
        ("reject_once", "Failed", "Left it alone."),
    ] {
        let before = client.session.blocks().len();
        client.submit("edit it");
        client
            .until(|session| session.interaction().is_some())
            .await;
        let Some(Interaction::Permission { id, request }) = client.session.interaction() else {
            panic!("expected a permission request");
        };
        let id = *id;
        assert_eq!(request.options.len(), 3);
        assert_eq!(client.session.phase(), Phase::Running);

        let forged = acp::PermissionOptionId::new("forged");
        assert_eq!(client.session.answer_permission(id, Some(&forged)), vec![]);
        let option = acp::PermissionOptionId::new(option);
        let effects = client.session.answer_permission(id, Some(&option));
        client.run(effects);
        client.until_idle().await;
        assert_eq!(
            outline(&client.session)[before..],
            [
                "user: edit it".to_string(),
                "thought: Let me think about this edit.".to_string(),
                format!("tool: Edit a.txt {status}"),
                format!("agent: {text}"),
            ]
        );
    }
    client.connection.shutdown().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn the_queue_goes_on_after_a_cancelled_permission() {
    let mut client = Client::mock(json!({"turns": [
        edit_turn(),
        {"match": "", "steps": [{"text": "You said {{prompt}}."}]},
    ]}))
    .await;
    client.submit("edit it");
    client.submit("one");
    client.submit("two");
    client
        .until(|session| session.interaction().is_some())
        .await;
    let effects = client.session.cancel();
    client.run(effects);
    assert_eq!(client.session.phase(), Phase::Cancelling);
    client.until_idle().await;
    assert_eq!(
        outline(&client.session)[2..],
        [
            "tool: Edit a.txt Failed",
            "Info: Interrupted.",
            "user: one",
            "agent: You said one.",
            "user: two",
            "agent: You said two."
        ]
    );
    client.connection.shutdown().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn history_is_loaded_before_the_first_message() {
    let cwd = std::env::temp_dir();
    let chunk = |kind: &str, text: &str| json!({"sessionUpdate": kind, "content": {"type": "text", "text": text}});
    let mut client = Client::mock(json!({
        "sessions": [{"session_id": "old", "cwd": cwd, "history": [
            chunk("user_message_chunk", "hello"),
            chunk("agent_message_chunk", "hi "),
            chunk("agent_message_chunk", "there"),
        ]}],
        "turns": [{"match": "", "steps": [{"text": "Welcome back."}]}],
    }))
    .await;
    let id = acp::SessionId::new("old");
    client.session = Session::new(id.clone());
    let load = client
        .connection
        .load_session(acp::LoadSessionRequest::new(id, cwd))
        .expect("session/load");
    client.session.load_started(load);
    client.submit("again");
    client
        .until(|session| session.phase() == Phase::Running)
        .await;
    client.until_idle().await;
    assert_eq!(
        outline(&client.session),
        [
            "user: hello",
            "agent: hi there",
            "user: again",
            "agent: Welcome back."
        ]
    );
    assert_eq!(client.session.modes().len(), 3, "from the load response");
    client.connection.shutdown().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn agent_that_ends_in_a_turn_closes_the_session() {
    let mut client = Client::mock(json!({"turns": [edit_turn()]})).await;
    client.submit("edit it");
    client
        .until(|session| session.interaction().is_some())
        .await;
    client.connection.shutdown().await;
    client
        .until(|session| session.phase() == Phase::Exited)
        .await;
    assert_eq!(client.session.interaction(), None);
    assert_eq!(outline(&client.session)[2], "tool: Edit a.txt Failed");
}

#[tokio::test(flavor = "multi_thread")]
async fn unknown_update_kinds_do_not_break_the_turn() {
    let line = |update: Value| {
        json!({"jsonrpc": "2.0", "method": "session/update",
               "params": {"sessionId": "s1", "update": update}})
        .to_string()
    };
    let text = |text: &str| {
        line(json!({"sessionUpdate": "agent_message_chunk",
                    "content": {"type": "text", "text": text}}))
    };
    let script = [
        text("before "),
        line(json!({"sessionUpdate": "hologram", "data": [1, 2]})),
        line(json!({"sessionUpdate": "tool_call"})),
        r#"{"jsonrpc": "2.0", "method": "session/hologram", "params": {}}"#.to_string(),
        text("after"),
    ]
    .map(|line| line + "\n")
    .concat();
    let program = build(&["-p", "sub-core", "--example", "raw_agent"]);
    let mut client = Client::connect(program, &[], &script).await;
    client.submit("go");
    client.until_idle().await;
    assert_eq!(
        outline(&client.session),
        ["user: go", "agent: before after"]
    );
    client.connection.shutdown().await;
}
