use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};

use crate::gate::{Gate, Policy, Refused};
use crate::shell::Shells;
use crate::{files, patch, search};

/// One call from the server's agent.
#[derive(Clone, Debug, Deserialize)]
pub struct ToolCall {
    pub call_id: String,
    pub name: String,
    #[serde(default)]
    pub arguments: Value,
}

#[derive(Clone, Debug, PartialEq, Serialize)]
pub struct ToolResult {
    pub call_id: String,
    /// MCP content blocks.
    pub content: Value,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub is_error: bool,
}

/// A tool as MCP describes it.
#[derive(Clone, Debug, PartialEq, Serialize)]
pub struct ToolDef {
    pub name: &'static str,
    pub description: &'static str,
    #[serde(rename = "inputSchema")]
    pub input_schema: Value,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub annotations: Option<Value>,
}

/// Stops a running call from another thread.
#[derive(Clone, Debug, Default)]
pub struct Cancel(Arc<AtomicBool>);

impl Cancel {
    pub fn cancel(&self) {
        self.0.store(true, Ordering::Release);
    }

    pub fn is_cancelled(&self) -> bool {
        self.0.load(Ordering::Acquire)
    }
}

/// A thread that panicked leaves nothing half-done in what we lock.
pub(crate) fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

pub(crate) enum Content {
    Text(String),
    Image { data: String, mime: &'static str },
}

/// The tool set each agent knows from its own harness.
pub fn default_profile_for_agent(agent: &str) -> &'static str {
    match agent {
        "claude" => "claude",
        "codex" => "codex",
        _ => "generic",
    }
}

/// Runs the agent's tools on this machine, behind the [`Gate`].
///
/// The gate asks nobody: the harness asks the user before a tool that writes
/// or runs anything. The gate enforces what holds whatever the server sends.
///
/// Calls block; run each on its own thread. Dropping the runtime stops the
/// background jobs.
pub struct Runtime {
    gate: Gate,
    profile: String,
    shells: Shells,
}

impl Drop for Runtime {
    fn drop(&mut self) {
        self.kill_background_jobs();
    }
}

/// The arguments of a call. A wrong type never turns into a default for
/// text, because an empty path means the workspace and an empty content
/// empties a file.
struct Args(Map<String, Value>);

impl Args {
    fn opt(&self, key: &str) -> Result<&str, String> {
        match self.0.get(key) {
            None | Some(Value::Null) => Ok(""),
            Some(Value::String(s)) => Ok(s),
            Some(_) => Err(format!("{key} must be a string")),
        }
    }

    fn need(&self, key: &str) -> Result<&str, String> {
        match self.0.get(key) {
            None | Some(Value::Null) => Err(format!("{key} is required")),
            _ => self.opt(key),
        }
    }

    fn path(&self) -> Result<&str, String> {
        match self.need("file_path")? {
            "" => Err("file_path is required".into()),
            p => Ok(p),
        }
    }

    fn int(&self, key: &str) -> i64 {
        self.0
            .get(key)
            .and_then(|v| v.as_i64().or_else(|| v.as_f64().map(|f| f as i64)))
            .unwrap_or(0)
    }

    fn flag(&self, key: &str) -> bool {
        self.0.get(key).and_then(Value::as_bool).unwrap_or(false)
    }
}

impl Runtime {
    /// `root` is the workspace, an absolute path. An empty or `auto` profile
    /// is chosen by the agent.
    pub fn new(
        root: &Path,
        home: Option<&Path>,
        agent: &str,
        profile: &str,
        policy: Policy,
    ) -> Result<Runtime, Refused> {
        let gate = Gate::new(root, home, policy)?;
        let profile = match profile {
            "" | "auto" => default_profile_for_agent(agent),
            p => p,
        };
        let shells = Shells::new(gate.root().to_path_buf());
        Ok(Runtime {
            gate,
            profile: profile.into(),
            shells,
        })
    }

    /// Holds reading and searching to the workspace too. Without this the
    /// agent may read what the user can, except what is denied.
    pub fn confined(mut self) -> Runtime {
        self.gate.confine();
        self
    }

    pub fn gate(&self) -> &Gate {
        &self.gate
    }

    pub fn profile(&self) -> &str {
        &self.profile
    }

    pub fn execute(&self, call: &ToolCall, cancel: &Cancel) -> ToolResult {
        let (content, is_error) = match self.run(call, cancel) {
            Ok(Content::Text(text)) => (json!([{"type": "text", "text": text}]), false),
            Ok(Content::Image { data, mime }) => (
                json!([{"type": "image", "data": data, "mimeType": mime}]),
                false,
            ),
            Err(text) => (json!([{"type": "text", "text": text}]), true),
        };
        ToolResult {
            call_id: call.call_id.clone(),
            content,
            is_error,
        }
    }

    fn run(&self, call: &ToolCall, cancel: &Cancel) -> Result<Content, String> {
        let args = Args(match &call.arguments {
            Value::Null => Map::new(),
            Value::Object(m) => m.clone(),
            _ => return Err("the arguments must be an object".into()),
        });
        let gate = &self.gate;
        let text = match call.name.as_str() {
            "read" => {
                return files::read(
                    gate,
                    args.need("path")?,
                    args.int("offset"),
                    args.int("limit"),
                    cancel,
                );
            }
            "write" => files::write(gate, args.need("path")?, args.need("content")?),
            "edit" => files::edit_many(
                gate,
                args.need("path")?,
                args.0
                    .get("edits")
                    .and_then(Value::as_array)
                    .ok_or("edits must be an array")?,
            ),
            "find" => search::glob(gate, args.opt("path")?, args.need("pattern")?, cancel),
            "ls" => search::list_dir(gate, args.opt("path")?),
            "grep" => search::grep(
                gate,
                args.opt("path")?,
                args.need("pattern")?,
                args.opt("glob")?,
                cancel,
            ),
            "bash" => {
                let mut shell = args;
                if let Some(timeout) = shell.0.get("timeout") {
                    let secs = timeout
                        .as_u64()
                        .filter(|v| *v > 0 && *v <= 2147483)
                        .ok_or("invalid timeout in seconds")?;
                    shell.0.insert("timeout".into(), json!(secs * 1000));
                }
                self.shell("bash", &shell, cancel)
            }
            "Read" | "read_file" => {
                return files::read(
                    gate,
                    args.path()?,
                    args.int("offset"),
                    args.int("limit"),
                    cancel,
                );
            }
            "Write" => files::write(gate, args.path()?, args.need("content")?),
            "Edit" => {
                let (old, new) = (args.need("old_string")?, args.need("new_string")?);
                files::edit(gate, args.path()?, old, new, args.flag("replace_all"))
            }
            "apply_patch" => patch::apply(gate, args.opt("input")?),
            "Glob" => search::glob(gate, args.opt("path")?, args.opt("pattern")?, cancel),
            "Grep" | "grep_files" => search::grep(
                gate,
                args.opt("path")?,
                args.opt("pattern")?,
                args.opt("glob")?,
                cancel,
            ),
            "list_dir" => search::list_dir(gate, args.opt("path")?),
            "Bash" | "PowerShell" | "exec_command" => self.shell(&call.name, &args, cancel),
            "BashOutput" => self.shells.output(args.opt("job_id")?),
            name => Err(format!("unknown local tool: {name}")),
        };
        text.map(Content::Text)
    }

    fn shell(&self, tool: &str, args: &Args, cancel: &Cancel) -> Result<String, String> {
        let command = match args.opt("command")? {
            "" => args.opt("cmd")?,
            c => c,
        };
        if command.is_empty() {
            return Err("command is required".into());
        }
        self.gate.authorize_shell(tool).map_err(|e| e.to_string())?;
        let workdir: Option<PathBuf> = match args.opt("workdir")? {
            "" => None,
            d => Some(self.gate.resolve(d).map_err(|e| e.to_string())?),
        };
        if args.flag("run_in_background") {
            return self.shells.start(command, workdir);
        }
        let timeout = match args.int("timeout") {
            0 => args.int("timeout_ms"),
            ms => ms,
        };
        self.shells.run(command, workdir, timeout, cancel)
    }

    /// Stops the background jobs and waits for them, two seconds at most
    /// before force is used. Call it before the program ends.
    pub fn kill_background_jobs(&self) {
        self.shells.kill_all();
    }

    /// The tools to offer the agent.
    pub fn tool_defs(&self) -> Vec<ToolDef> {
        let read_only = || Some(json!({"readOnlyHint": true}));
        let def = |name, description, props: Value, required: &[&str], annotations| ToolDef {
            name,
            description,
            input_schema: if required.is_empty() {
                json!({"type": "object", "properties": props})
            } else {
                json!({"type": "object", "properties": props, "required": required})
            },
            annotations,
        };
        let (s, i, b) = (
            json!({"type": "string"}),
            json!({"type": "integer"}),
            json!({"type": "boolean"}),
        );
        if matches!(self.profile.as_str(), "pi" | "omp") {
            return vec![
                def(
                    "read",
                    "Read a local file or image.",
                    json!({"path":s,"offset":i,"limit":i}),
                    &["path"],
                    read_only(),
                ),
                def(
                    "write",
                    "Write a local file.",
                    json!({"path":s,"content":s}),
                    &["path", "content"],
                    None,
                ),
                def(
                    "edit",
                    "Apply unique non-overlapping replacements to the original file.",
                    json!({"path":s,"edits":{"type":"array","minItems":1,"items":{"type":"object","properties":{"oldText":s,"newText":s},"required":["oldText","newText"]}}}),
                    &["path", "edits"],
                    None,
                ),
                def(
                    "bash",
                    "Run a local command. Timeout in seconds.",
                    json!({"command":s,"timeout":i}),
                    &["command"],
                    None,
                ),
                def(
                    "grep",
                    "Search local files.",
                    json!({"pattern":s,"path":s,"glob":s}),
                    &["pattern"],
                    read_only(),
                ),
                def(
                    "find",
                    "Find local files by glob.",
                    json!({"pattern":s,"path":s}),
                    &["pattern"],
                    read_only(),
                ),
                def(
                    "ls",
                    "List a local directory.",
                    json!({"path":s}),
                    &[],
                    read_only(),
                ),
            ];
        }
        if self.profile == "codex" {
            return vec![
                def(
                    "exec_command",
                    "Execute a shell command on the user's local machine in the project workspace.",
                    json!({"cmd": s, "workdir": s, "timeout_ms": i, "run_in_background": b}),
                    &["cmd"],
                    None,
                ),
                def(
                    "apply_patch",
                    "Apply a V4A unified patch (*** Begin Patch ... *** End Patch) to local project files.",
                    json!({"input": s}),
                    &["input"],
                    None,
                ),
                def(
                    "read_file",
                    "Read a local file (1-based offset/limit) or image.",
                    json!({"file_path": s, "offset": i, "limit": i}),
                    &["file_path"],
                    read_only(),
                ),
                def(
                    "grep_files",
                    "Search local project files using ripgrep.",
                    json!({"pattern": s, "path": s, "glob": s}),
                    &["pattern"],
                    read_only(),
                ),
                def(
                    "list_dir",
                    "List files and directories under a local path.",
                    json!({"path": s}),
                    &[],
                    read_only(),
                ),
            ];
        }
        vec![
            def(
                "Read",
                "Reads a local file (cat -n format, up to 2000 lines) or image (PNG/JPG/GIF/WEBP).",
                json!({"file_path": s, "offset": i, "limit": i}),
                &["file_path"],
                read_only(),
            ),
            def(
                "Write",
                "Writes a local file (creating parent directories). Prefer Edit for existing files.",
                json!({"file_path": s, "content": s}),
                &["file_path", "content"],
                None,
            ),
            def(
                "Edit",
                "Exact string replacement in a local file. Requires unique old_string unless replace_all is true.",
                json!({"file_path": s, "old_string": s, "new_string": s, "replace_all": b}),
                &["file_path", "old_string", "new_string"],
                None,
            ),
            def(
                "Glob",
                "Finds local files matching a glob pattern (skips .git and node_modules).",
                json!({"pattern": s, "path": s}),
                &["pattern"],
                read_only(),
            ),
            def(
                "Grep",
                "Searches local files using ripgrep.",
                json!({"pattern": s, "path": s, "glob": s}),
                &["pattern"],
                read_only(),
            ),
            def(
                if cfg!(windows) { "PowerShell" } else { "Bash" },
                "Executes a shell command locally (persists cwd across calls; default timeout 120000ms, max 600000ms; supports run_in_background).",
                json!({"command": s, "timeout": i, "description": s, "run_in_background": b}),
                &["command"],
                None,
            ),
            def(
                "BashOutput",
                "Reads output and status of a background shell job.",
                json!({"job_id": s}),
                &["job_id"],
                read_only(),
            ),
        ]
    }
}
