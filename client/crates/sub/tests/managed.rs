//! The installed entry point must not interpret UI options as native PTY agents.
#![cfg(unix)]
#![allow(clippy::expect_used, clippy::unwrap_used)]
use std::process::{Command, Output, Stdio};

use serde_json::{Value, json};

struct Project(tempfile::TempDir);
impl Project {
    fn new() -> Self {
        let dir = tempfile::tempdir().unwrap();
        let agent =
            std::path::Path::new(env!("CARGO_BIN_EXE_sub-next")).with_file_name("sub-mock-agent");
        assert!(
            Command::new(env!("CARGO"))
                .args(["build", "--quiet", "-p", "sub-mock-agent"])
                .args(if agent.parent().is_some_and(|p| p.ends_with("release")) {
                    vec!["--release"]
                } else {
                    vec![]
                })
                .status()
                .unwrap()
                .success()
        );
        let scenario = dir.path().join("scenario.json");
        let settings = json!({"state_dir":dir.path().join("mock"),"turns":[
            {"match":"","steps":[{"text":"reply to {{prompt}}"}]}]});
        std::fs::write(&scenario, settings.to_string()).unwrap();
        let cmd = json!([agent, "--scenario", scenario]);
        std::fs::write(
            dir.path().join("config.toml"),
            format!(
                "default_agent = \"local:mock\"\n[[local.agents]]\nid = \"mock\"\ncommand = {cmd}\n"
            ),
        )
        .unwrap();
        Self(dir)
    }
    fn run(&self, args: &[&str]) -> Output {
        Command::new(env!("CARGO_BIN_EXE_sub-next"))
            .args(args)
            .current_dir(self.0.path())
            .env("HOME", self.0.path())
            .env("SUB2AGENT_CONFIG", self.0.path().join("config.toml"))
            .env("SUB2AGENT_PROG", "sub")
            .env("XDG_RUNTIME_DIR", self.0.path().join("run"))
            .env_remove("SUB2AGENT_SERVER")
            .env_remove("SUB2AGENT_TOKEN")
            .stdin(Stdio::null())
            .output()
            .unwrap()
    }
    fn ok(&self, args: &[&str]) -> String {
        let out = self.run(args);
        assert!(out.status.success(), "{args:?}: {out:?}");
        String::from_utf8(out.stdout).unwrap()
    }
}
impl Drop for Project {
    fn drop(&mut self) {
        let _ = self.run(&["host", "stop"]);
    }
}

#[test]
fn top_level_print_continue_and_resume_reach_the_same_host_session() {
    let project = Project::new();
    let out = project.ok(&[
        "--agent",
        "local:mock",
        "-p",
        "first",
        "--output-format",
        "json",
    ]);
    let response: Value = serde_json::from_str(out.trim()).unwrap();
    let id = response["session_id"].as_str().unwrap();
    assert!(id.starts_with("s_"), "{out}");
    assert!(out.contains("reply to first"), "{out}");
    assert!(
        project
            .ok(&["-c", "-p", "second"])
            .contains("reply to second")
    );
    assert!(
        project
            .ok(&["-r", id, "-p", "third"])
            .contains("reply to third")
    );
    let listed = project.ok(&["sessions"]);
    assert!(
        listed.contains(id) && listed.contains("local:mock"),
        "{listed}"
    );
    assert_eq!(listed.matches("local:mock").count(), 1, "{listed}");
    let out = project.run(&["attach", "s_missing"]);
    assert!(!out.status.success());
    assert!(
        String::from_utf8_lossy(&out.stderr).contains("this folder"),
        "{out:?}"
    );
}

#[test]
fn help_names_the_installed_program_and_interactive_routes() {
    let project = Project::new();
    let help = project.ok(&["--help"]);
    for word in [
        "Usage: sub ",
        "--agent",
        "--resume",
        "--print",
        "sessions",
        "attach",
    ] {
        assert!(help.contains(word), "{word}: {help}");
    }
    assert!(!help.contains("sub-next"), "{help}");
}

#[test]
fn a_script_prompt_with_a_key_cannot_become_a_public_session_title() {
    let project = Project::new();
    let key = "sub_k_inert_example_fixture";
    let _ = project.ok(&["-p", key]);
    let list = project.ok(&["sessions"]);
    assert!(
        !list.contains(key),
        "sensitive prompt was used as a session title"
    );
    let index = std::fs::read_to_string(project.0.path().join("host/sessions.json")).unwrap();
    assert!(
        !index.contains(key),
        "the Host stored a credential in its index"
    );
}

#[test]
fn session_list_selects_the_requested_workspace_and_config() {
    let project = Project::new();
    let dir = project.0.path().join("nested");
    std::fs::create_dir(&dir).unwrap();
    let out = project.ok(&[
        "--agent",
        "local:mock",
        "-C",
        "nested",
        "-p",
        "nested job",
        "--output-format",
        "json",
    ]);
    let id: Value = serde_json::from_str(&out).unwrap();
    let id = id["session_id"].as_str().unwrap();
    let cfg = project.0.path().join("config.toml");
    let listed = project.ok(&[
        "sessions",
        "--config",
        cfg.to_str().unwrap(),
        "-C",
        "nested",
    ]);
    assert!(listed.contains(id), "{listed}");
    assert!(!project.ok(&["sessions"]).contains(id));
    let rows: Value =
        serde_json::from_str(&project.ok(&["sessions", "-C", "nested", "--json"])).unwrap();
    assert_eq!(rows[0]["session_id"], id);
    assert_eq!(rows[0]["agent"], "local:mock");
    assert!(
        !rows[0].to_string().contains("generation"),
        "only public fields belong here"
    );
    let other = project.run(&["attach", id]);
    assert!(!other.status.success());
    assert!(String::from_utf8_lossy(&other.stderr).contains("this folder"));
}

#[test]
fn parent_components_in_cwd_do_not_hide_the_existing_workspace() {
    let project = Project::new();
    std::fs::create_dir(project.0.path().join("nested")).unwrap();
    let result: Value = serde_json::from_str(&project.ok(&[
        "-C",
        "nested",
        "-p",
        "first",
        "--output-format",
        "json",
    ]))
    .unwrap();
    let id = &result["session_id"];
    let dir = "nested/../nested";
    let rows: Value =
        serde_json::from_str(&project.ok(&["sessions", "-C", dir, "--json"])).unwrap();
    assert_eq!(&rows[0]["session_id"], id, "{rows}");
    let next: Value = serde_json::from_str(&project.ok(&[
        "-C",
        dir,
        "-c",
        "-p",
        "second",
        "--output-format",
        "json",
    ]))
    .unwrap();
    assert_eq!(&next["session_id"], id);
}

#[test]
fn a_session_of_the_agents_own_program_opens_by_name_but_never_with_continue() {
    let project = Project::new();
    let config = project.0.path().join("config.toml");
    let text = std::fs::read_to_string(&config).unwrap();
    let (_, entry) = text.split_once("[[local.agents]]").unwrap();
    let entry = entry.replace("\"mock\"", "\"claude\"");
    std::fs::write(&config, format!("{text}[[local.agents]]{entry}")).unwrap();

    let cwd = project.0.path().canonicalize().unwrap();
    let key = cwd.to_str().unwrap();
    let key = key.replace(|c: char| !c.is_ascii_alphanumeric(), "-");
    let native = "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a";
    let dir = project.0.path().join(".claude/projects").join(key);
    std::fs::create_dir_all(&dir).unwrap();
    let line = json!({"type": "user", "cwd": cwd, "message": {"content": "from the terminal"}});
    std::fs::write(dir.join(format!("{native}.jsonl")), format!("{line}\n")).unwrap();
    let state = project.0.path().join("mock/sessions");
    std::fs::create_dir_all(&state).unwrap();
    let record = json!({"session_id": native, "cwd": cwd, "history": []});
    std::fs::write(state.join(format!("{native}.json")), record.to_string()).unwrap();

    let rows = || -> Value { serde_json::from_str(&project.ok(&["sessions", "--json"])).unwrap() };
    let listed = rows();
    assert_eq!(listed[0]["title"], "from the terminal", "{listed}");
    assert_eq!(listed[0]["agent"], "local:claude");
    assert_eq!(listed[0]["native"], true);
    let id = listed[0]["session_id"].as_str().unwrap();
    let out = project.run(&["-c", "-p", "no"]);
    assert!(!out.status.success(), "{out:?}");
    let out = project.ok(&["-r", "from the terminal", "-p", "again"]);
    assert!(out.contains("reply to again"), "{out}");
    let listed = rows();
    assert_eq!(listed.as_array().unwrap().len(), 1, "{listed}");
    assert_eq!(listed[0]["session_id"], id);
    assert_eq!(listed[0]["native"], false);
    // It is a conversation of this program now.
    assert!(project.ok(&["-c", "-p", "more"]).contains("reply to more"));
}
