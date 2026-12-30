//! Runs the agent's tool calls, all of them through the gate.

use std::path::Path;
use std::sync::Arc;

use serde_json::{Value, json};
use sub_gate::{Cancel, Policy, ProjectSync, Runtime, Shell, SyncBundle, ToolCall, ToolResult};
use sub_wire::config::{ClientConfig, ShellPolicy};
use sub_wire::proto::McpCallPayload;

use crate::Error;
use crate::session::Options;

/// What the config denies, and our own files.
fn denied(config: &ClientConfig, config_path: Option<&Path>) -> Result<Vec<String>, Error> {
    // Configs under XDG_CONFIG_HOME and explicit --config paths can
    // lie outside the default protected location, even in a project.
    // Deny only our own files, never the project containing them.
    let mut deny_paths = config.policy.deny_paths.clone();
    if let Some(path) = config_path {
        let path = std::path::absolute(path).map_err(|e| Error::Setup(e.to_string()))?;
        for private in [
            path.with_file_name("config.toml"),
            path.with_file_name(sub_wire::config::CUSTOM_STATE_DIR),
            path.with_file_name(sub_wire::config::MACHINE_ID_FILE),
            path.with_file_name("tui").join("history.jsonl"),
            path.with_file_name("tui").join("ui.json"),
            path.with_file_name("host").join("sessions.json"),
            path.with_file_name("host").join("host.log"),
            path,
        ] {
            let name = private
                .to_str()
                .ok_or_else(|| Error::Setup("the config path is not valid Unicode".into()))?;
            deny_paths.push(name.to_owned());
        }
    }
    Ok(deny_paths)
}

pub(crate) struct Tools {
    runtime: Arc<Runtime>,
    stop: Cancel,
}

impl Tools {
    pub fn new(config: &ClientConfig, options: &Options) -> Result<Tools, Error> {
        let deny_paths = denied(config, options.config_path.as_deref())?;
        let policy = Policy {
            shell: match config.policy.shell {
                ShellPolicy::Allow => Shell::Allow,
                ShellPolicy::Deny => Shell::Deny,
            },
            deny_paths,
            add_dirs: config.policy.add_dirs.clone(),
        };
        let home = options.home.as_deref();
        let profile = match (
            options.size,
            options.agent.as_str(),
            config.tools.profile.as_str(),
        ) {
            (None, "pi" | "omp", "auto" | "") => options.agent.as_str(),
            (_, _, profile) => profile,
        };
        let runtime = Runtime::new(&options.cwd, home, &options.agent, profile, policy)
            .map_err(|e| Error::Setup(e.to_string()))?;
        Ok(Tools {
            runtime: Arc::new(runtime),
            stop: Cancel::default(),
        })
    }

    /// The tools of a folder shared with external agents: the config's added
    /// folders do not count, and reading ends at the folder too.
    pub fn shared(
        config: &ClientConfig,
        folder: &Path,
        home: Option<&Path>,
        config_path: Option<&Path>,
        shell: bool,
    ) -> Result<Tools, Error> {
        let policy = Policy {
            shell: match shell && config.policy.shell == ShellPolicy::Allow {
                true => Shell::Allow,
                false => Shell::Deny,
            },
            deny_paths: denied(config, config_path)?,
            add_dirs: Vec::new(),
        };
        let runtime = Runtime::new(folder, home, "claude", "claude", policy)
            .map_err(|e| Error::Setup(e.to_string()))?;
        Ok(Tools {
            runtime: Arc::new(runtime.confined()),
            stop: Cancel::default(),
        })
    }

    pub fn root(&self) -> &Path {
        self.runtime.gate().root()
    }

    pub fn profile(&self) -> &str {
        self.runtime.profile()
    }

    pub fn list(&self) -> Value {
        json!({"tools": self.runtime.tool_defs()})
    }

    // The runtime implements several tool profiles. Only the catalog
    // actually registered for this workspace can be used by this agent.
    pub fn offers(&self, name: &str) -> bool {
        self.runtime.tool_defs().iter().any(|t| t.name == name)
    }

    pub fn execute(&self, call: ToolCall, stop: &Cancel) -> Option<ToolResult> {
        (!stop.is_cancelled()).then(|| self.runtime.execute(&call, stop))
    }

    /// Reads the project's files: blocks.
    pub fn project(&self, config: &ClientConfig, agent: &str) -> Result<SyncBundle, String> {
        let want = ProjectSync {
            instructions: config.project.sync_instructions,
            skills: config.project.sync_skills,
            safe_settings: config.project.sync_safe_settings,
        };
        sub_gate::collect_project_sync(self.runtime.gate(), agent, want).map_err(|e| e.to_string())
    }

    /// Always answers: the agent waits for it.
    pub async fn run(&self, call: McpCallPayload) -> ToolResult {
        let arguments = match call.arguments.as_str() {
            "" => Ok(Value::Null),
            _ => call.arguments.decode::<Value>(),
        };
        let call_id = call.call_id;
        let failed = |why: String| ToolResult {
            call_id: call_id.clone(),
            content: json!([{"type": "text", "text": why}]),
            is_error: true,
        };
        let arguments = match arguments {
            Ok(arguments) => arguments,
            Err(e) => return failed(format!("bad arguments: {e}")),
        };
        let call = ToolCall {
            call_id: call_id.clone(),
            name: call.name,
            arguments,
        };
        let (runtime, stop) = (self.runtime.clone(), self.stop.clone());
        tokio::task::spawn_blocking(move || runtime.execute(&call, &stop))
            .await
            .unwrap_or_else(|_| failed("the local tool crashed".into()))
    }

    /// Stops what runs, background jobs too.
    pub async fn stop(&self) {
        self.stop.cancel();
        let runtime = self.runtime.clone();
        let _ = tokio::task::spawn_blocking(move || runtime.kill_background_jobs()).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn custom_config_and_host_state_are_private_even_when_the_project_contains_them() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path();
        let mut options = Options::new("claude", root);
        options.home = Some(root.into());
        options.config_path = Some(root.join("custom.toml"));
        let tools = Tools::new(&ClientConfig::default(), &options).unwrap();
        for path in [
            "custom.toml",
            "config.toml",
            "host/sessions.json",
            "host/host.log",
            "tui/history.jsonl",
            "tui/ui.json",
            ".sub2agent-state/others/host/sessions.json",
            ".sub2agent-state/others/tui/history.jsonl",
            "main.rs",
        ] {
            std::fs::create_dir_all(root.join(path).parent().unwrap()).unwrap();
            std::fs::write(root.join(path), "fixture").unwrap();
            for name in ["Read", "Write"] {
                let call = ToolCall {
                    call_id: "test".into(),
                    name: name.into(),
                    arguments: json!({"file_path":path,"content":"new"}),
                };
                let result = tools.execute(call, &Cancel::default()).unwrap();
                assert_eq!(
                    result.is_error,
                    path != "main.rs",
                    "{name} {path}: {result:?}"
                );
            }
        }
    }
}
