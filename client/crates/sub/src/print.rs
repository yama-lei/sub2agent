//! `sub-next run -p`: one turn without the terminal interface, for scripts.

use std::io::{IsTerminal, Read, Write};
use std::path::PathBuf;

use acp_client::schema as acp;
use acp_client::{AcpError, AgentCommand, AgentConnection, AgentEvent, ClientOptions};
use clap::ValueEnum;
use serde_json::{Value, json};

/// What `-p` exits with. Documented in `--help`.
pub const FINISHED: i32 = 0;
pub const FAILED: i32 = 1;
pub const USAGE: i32 = 2;
pub const LOGIN: i32 = 3;
pub const REFUSED: i32 = 4;
pub const INTERRUPTED: i32 = 130;

#[derive(Clone, Copy, Default, PartialEq, Eq, ValueEnum)]
pub enum Format {
    /// The reply only
    #[default]
    Text,
    /// One object with the reply, at the end
    Json,
    /// One object per line, as things happen
    StreamJson,
}

pub struct Print {
    pub agent: AgentCommand,
    /// Even an old Host lacking session metadata must fail closed.
    pub managed: bool,
    pub cwd: PathBuf,
    pub prompt: Option<String>,
    pub format: Format,
    /// `Some(None)`: the newest conversation of the folder.
    pub resume: Option<Option<String>>,
}

/// The outcome, also when nothing could be sent.
struct Outcome {
    code: i32,
    error: Option<String>,
    session_id: Option<String>,
    stop_reason: Option<Value>,
}

impl Outcome {
    fn failed(code: i32, error: impl Into<String>) -> Self {
        Self {
            code,
            error: Some(error.into()),
            session_id: None,
            stop_reason: None,
        }
    }
}

/// Says why no turn can run, in the format asked for.
pub fn not_ready(format: Format, error: &str) -> i32 {
    finish(format, &Run::default(), Outcome::failed(LOGIN, error))
}

/// Runs one turn and returns the exit code.
pub async fn run(print: Print) -> i32 {
    let mut text = print.prompt.clone().unwrap_or_default();
    // Piped input goes after the prompt, as in `git diff | sub-next run -p "review" -- …`.
    let stdin = std::io::stdin();
    if !stdin.is_terminal() {
        let mut piped = String::new();
        if let Err(error) = stdin.lock().read_to_string(&mut piped) {
            return finish(
                print.format,
                &Run::default(),
                Outcome::failed(USAGE, format!("stdin: {error}")),
            );
        }
        if !piped.trim().is_empty() {
            text = if text.is_empty() {
                piped
            } else {
                format!("{text}\n\n{piped}")
            };
        }
    }
    if text.trim().is_empty() {
        let error = "Nothing to send: give a prompt after -p, or pipe it in";
        return finish(print.format, &Run::default(), Outcome::failed(USAGE, error));
    }
    let mut run = Run {
        format: print.format,
        ..Run::default()
    };
    let outcome = tokio::select! {
        outcome = turn(&print, &text, &mut run) => outcome,
        () = crate::local::interrupted() => Outcome::failed(INTERRUPTED, "Interrupted"),
    };
    finish(print.format, &run, outcome)
}

/// What the turn produced so far.
#[derive(Default)]
struct Run {
    format: Format,
    reply: String,
    denials: Vec<Value>,
}

async fn turn(print: &Print, text: &str, run: &mut Run) -> Outcome {
    let options = ClientOptions {
        name: "sub".to_string(),
        title: Some("sub".to_string()),
        version: sub_host::VERSION.to_string(),
        terminal_auth: false,
    };
    let (connection, mut events) =
        match AgentConnection::connect_for_print(print.agent.clone(), &options).await {
            Ok(connected) => connected,
            Err(error) => return Outcome::failed(FAILED, error.to_string()),
        };
    if (print.managed || connection.caps().host_session()) && !connection.caps().host_print() {
        connection.shutdown().await;
        return Outcome::failed(
            FAILED,
            "The Local Host cannot isolate scripted turns. Finish active work and run sub host stop before retrying.",
        );
    }
    let session_id = match open(&connection, &mut events, print).await {
        Ok(id) => id,
        Err(error) => {
            connection.shutdown().await;
            return error_outcome(&error, None);
        }
    };
    let id = session_id.to_string();
    run.emit(json!({"type": "init", "session_id": id}));
    let request = acp::PromptRequest::new(session_id.clone(), vec![text.into()]);
    let outcome = match connection.prompt(request) {
        Ok(_) => follow(&connection, &mut events, run, &session_id).await,
        Err(error) => error_outcome(&error, Some(&id)),
    };
    connection.shutdown().await;
    Outcome {
        session_id: Some(id),
        ..outcome
    }
}

/// Opens a new conversation, or the one asked for.
async fn open(
    connection: &AgentConnection,
    events: &mut tokio::sync::mpsc::UnboundedReceiver<AgentEvent>,
    print: &Print,
) -> Result<acp::SessionId, AcpError> {
    let cwd = print.cwd.clone();
    let id = match &print.resume {
        None => {
            let request = acp::NewSessionRequest::new(cwd);
            return Ok(connection.new_session(request).await?.session_id);
        }
        Some(Some(id)) => acp::SessionId::new(id.as_str()),
        Some(None) => {
            let request = acp::ListSessionsRequest::new().cwd(cwd.clone());
            let listed = connection.list_sessions(request).await?.sessions;
            let newest = listed
                .into_iter()
                .max_by(|a, b| a.updated_at.cmp(&b.updated_at));
            match newest {
                Some(info) => info.session_id,
                None => {
                    return Err(AcpError::new(
                        -32002,
                        "No earlier conversation in this folder",
                    ));
                }
            }
        }
    };
    if connection.caps().resume_session() {
        let request = acp::ResumeSessionRequest::new(id.clone(), cwd);
        connection.resume_session(request).await?;
        return Ok(id);
    }
    connection.load_session(acp::LoadSessionRequest::new(id.clone(), cwd))?;
    // What was said before is replayed; only the new turn is printed.
    while let Some(event) = events.recv().await {
        match event {
            AgentEvent::LoadFinished { result, .. } => return result.map(|_| id),
            AgentEvent::Exited { reason, .. } => return Err(AcpError::new(-32603, reason)),
            _ => {}
        }
    }
    Err(AcpError::new(-32603, "The agent has gone"))
}

/// Prints what the agent does until the turn ends.
async fn follow(
    connection: &AgentConnection,
    events: &mut tokio::sync::mpsc::UnboundedReceiver<AgentEvent>,
    run: &mut Run,
    session_id: &acp::SessionId,
) -> Outcome {
    while let Some(event) = events.recv().await {
        match event {
            AgentEvent::SessionUpdate(note) if note.session_id == *session_id => {
                if let acp::SessionUpdate::AgentMessageChunk(chunk) = &note.update
                    && let acp::ContentBlock::Text(piece) = &chunk.content
                {
                    run.reply.push_str(&piece.text);
                }
                run.emit(json!({"type": "update", "update": note.update}));
            }
            AgentEvent::PermissionRequested { id, request } => {
                refuse(connection, id, &request, run);
            }
            AgentEvent::ElicitationRequested { id, .. } => {
                eprintln!("Declined a question of the agent: no terminal to answer it");
                let response = acp::CreateElicitationResponse::new(acp::ElicitationAction::Decline);
                connection.respond_elicitation(id, response);
            }
            AgentEvent::PromptFinished { result, .. } => {
                return match result {
                    Ok(response) => {
                        let code = match response.stop_reason {
                            acp::StopReason::EndTurn if !run.denials.is_empty() => REFUSED,
                            acp::StopReason::EndTurn => FINISHED,
                            acp::StopReason::Cancelled => INTERRUPTED,
                            _ => FAILED,
                        };
                        Outcome {
                            code,
                            error: None,
                            session_id: None,
                            stop_reason: serde_json::to_value(response.stop_reason).ok(),
                        }
                    }
                    Err(error) => error_outcome(&error, None),
                };
            }
            AgentEvent::Exited { reason, .. } => return Outcome::failed(FAILED, reason),
            _ => {}
        }
    }
    Outcome::failed(FAILED, "The agent has gone")
}

/// Without a terminal nobody can answer, so the request is refused, once.
fn refuse(
    connection: &AgentConnection,
    id: acp_client::PendingRequestId,
    request: &acp::RequestPermissionRequest,
    run: &mut Run,
) {
    let title = request
        .tool_call
        .fields
        .title
        .as_deref()
        .unwrap_or("a tool");
    let title = sub_render::sanitize(title).replace('\n', " ");
    eprintln!("Refused: {title} (no terminal to ask for permission)");
    let reject = request
        .options
        .iter()
        .find(|option| option.kind == acp::PermissionOptionKind::RejectOnce);
    let outcome = match reject {
        Some(option) => acp::RequestPermissionOutcome::Selected(
            acp::SelectedPermissionOutcome::new(option.option_id.clone()),
        ),
        None => acp::RequestPermissionOutcome::Cancelled,
    };
    connection.respond_permission(id, outcome);
    let denial =
        json!({"tool_call_id": request.tool_call.tool_call_id.to_string(), "title": title});
    run.emit(json!({"type": "permission_denied", "denial": denial}));
    run.denials.push(denial);
}

fn error_outcome(error: &AcpError, session_id: Option<&str>) -> Outcome {
    let (code, text) = if error.is_auth_required() {
        (
            LOGIN,
            format!(
                "Log in first: run {} run -- <agent> and use /login",
                crate::cloud::prog()
            ),
        )
    } else {
        (FAILED, error.to_string())
    };
    Outcome {
        session_id: session_id.map(str::to_string),
        ..Outcome::failed(code, text)
    }
}

impl Run {
    fn emit(&self, value: Value) {
        if self.format == Format::StreamJson {
            line(&value);
        }
    }
}

fn line(value: &Value) {
    // A closed pipe ends the output, not the program.
    let _ = writeln!(std::io::stdout(), "{value}");
}

/// Prints the result and says what to exit with.
fn finish(format: Format, run: &Run, outcome: Outcome) -> i32 {
    if let Some(error) = &outcome.error {
        eprintln!("{}", sub_render::sanitize(error));
    }
    match format {
        Format::Text => {
            let reply = sub_render::sanitize(&run.reply);
            if !reply.is_empty() {
                let _ = writeln!(std::io::stdout(), "{}", reply.trim_end());
            }
        }
        Format::Json | Format::StreamJson => line(&json!({
            "type": "result",
            "is_error": outcome.code != FINISHED,
            "exit_code": outcome.code,
            "result": run.reply,
            "error": outcome.error,
            "session_id": outcome.session_id,
            "stop_reason": outcome.stop_reason,
            "permission_denials": run.denials,
        })),
    }
    outcome.code
}
