//! The client half of the tests of the Go package `internal/config`.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::collections::BTreeMap;
use std::fs;
use std::path::PathBuf;
use std::time::Duration;

use sub_wire::Secret;
use sub_wire::config::*;

struct Dir(tempfile::TempDir);

impl Dir {
    fn new() -> Self {
        Self(tempfile::tempdir().unwrap())
    }

    fn file(&self, text: &str) -> PathBuf {
        let path = self.0.path().join("config.toml");
        fs::write(&path, text).unwrap();
        path
    }

    fn error(&self, text: &str) -> String {
        let error = read_client_file(&self.file(text)).expect_err(text);
        format!("{error}\n{error:?}")
    }
}

#[test]
fn load_client_toml() {
    let dir = Dir::new();
    let path = dir.0.path().join("client.toml");
    let config = ClientConfig {
        server: "wss://gw.example.com/v1/session".into(),
        token: Secret::new("sub_k_test"),
        default_agent: "codex".into(),
        ..ClientConfig::default()
    };
    write_client(&path, &config).unwrap();
    assert_eq!(read_client_file(&path).unwrap(), config);
    let got = load_client_with(&path, |name| {
        (name == "SUB2AGENT_TOKEN").then(|| "sub_k_env_override".into())
    })
    .unwrap();
    assert_eq!(got.server, config.server);
    assert_eq!(got.default_agent, "codex");
    assert_eq!(got.token.expose(), "sub_k_env_override");
}

#[test]
fn unknown_config_key_is_rejected() {
    let error = Dir::new().error("[policy]\ndeny_path = [\"~/secrets\"]\n");
    assert!(error.contains("policy.deny_path"), "{error}");
}

#[test]
fn retired_policy_keys_still_load() {
    let path_dir = Dir::new();
    let path = path_dir.file(
        "[policy]\nmode = \"local-single\"\naccept_edits_in_cwd = true\nallow_prefixes = [\"go test\"]\n",
    );
    assert_eq!(
        read_client_file(&path).unwrap().policy.shell,
        ShellPolicy::Allow
    );
    update_client(&path, |c| c.server = "wss://example.test".into()).unwrap();
    let written = fs::read_to_string(&path).unwrap();
    for key in ["mode", "accept_edits_in_cwd", "allow_prefixes"] {
        let key = format!("{key} =");
        assert!(
            !written.lines().any(|l| l.trim_start().starts_with(&key)),
            "{key} was written back:\n{written}"
        );
    }
}

#[test]
fn unknown_shell_policy_is_rejected() {
    let error = Dir::new().error("[policy]\nshell = \"ask\"\n");
    assert!(error.contains("shell"), "{error}");
}

#[test]
fn terminal_predict_defaults_and_rejects_unknown() {
    let dir = Dir::new();
    let old = dir.file("default_agent = \"codex\"\n");
    assert_eq!(
        read_client_file(&old).unwrap().terminal.predict,
        Predict::Adaptive
    );
    let error = dir.error("[terminal]\npredict = \"sometimes\"\n");
    assert!(error.contains("terminal.predict"), "{error}");
}

/// The Go test sets an unknown shell policy, which the type rules out here.
#[test]
fn update_client_refuses_invalid_and_keeps_file() {
    let dir = Dir::new();
    let path = dir.0.path().join("config.toml");
    update_client(&path, |c| c.token = Secret::new("sub_k_x")).unwrap();
    let before = fs::read_to_string(&path).unwrap();
    let error = update_client(&path, |c| {
        c.token = Secret::new("changed");
        c.local.agents.push(LocalAgent {
            id: "a b".into(),
            ..LocalAgent::default()
        });
    })
    .unwrap_err();
    assert!(error.to_string().contains("a b"), "{error}");
    assert_eq!(fs::read_to_string(&path).unwrap(), before);
    // Nor is a half-written file left beside it.
    assert_eq!(fs::read_dir(dir.0.path()).unwrap().count(), 1);

    assert!("ask".parse::<ShellPolicy>().is_err());
    assert!("sometimes".parse::<Predict>().is_err());
    for ok in ["", "20s", "1m30s"] {
        assert!(valid_keepalive(ok).is_ok(), "{ok:?}");
    }
    for bad in ["20", "-1s", "0s", "soon"] {
        assert!(valid_keepalive(bad).is_err(), "{bad:?} accepted");
    }
}

/// Go does the same: the launcher checks a keepalive before saving it, but a
/// bad one typed into the file passes without a word.
#[test]
fn bad_keepalive_in_the_file_means_the_default() {
    let path_dir = Dir::new();
    let config = read_client_file(&path_dir.file("keepalive = \"soon\"\n")).unwrap();
    assert_eq!(config.keepalive_interval(), Duration::from_secs(20));
}

#[test]
fn local_agents_load_and_reject_bad_entries() {
    let dir = Dir::new();
    let path = dir.file(
        r#"
[[local.agents]]
id = "gemini"
name = "Gemini"
command = ["gemini", "--experimental-acp"]
prompt = ["image", "embedded_context"]
env = { GEMINI_X = "1" }

[[local.agents]]
id = "codex"
disabled = true
"#,
    );
    let agents = read_client_file(&path).unwrap().local.agents;
    assert_eq!(agents.len(), 2);
    assert_eq!(agents[0].command[1], "--experimental-acp");
    assert_eq!(
        agents[0].env,
        BTreeMap::from([("GEMINI_X".to_owned(), Secret::new("1"))])
    );
    assert!(agents[1].disabled);

    let one = "[[local.agents]]\nid = \"x\"\ncommand = [\"x\"]\n";
    for (what, text) in [
        ("bad id", one.replace("\"x\"\nc", "\"a b\"\nc")),
        ("duplicate id", one.repeat(2)),
        ("no command", "[[local.agents]]\nid = \"x\"\n".into()),
        ("translate", format!("{one}translate = \"gemini\"\n")),
        ("prompt content", format!("{one}prompt = [\"video\"]\n")),
    ] {
        assert!(
            read_client_file(&dir.file(&text)).is_err(),
            "{what}: loaded"
        );
    }
}

#[test]
fn secrets_stay_out_of_debug_output_and_errors() {
    let dir = Dir::new();
    let good = "token = \"sub_k_hidden\"\n[transcript]\nkey = \"sub_k_hidden\"\n\
        [[local.agents]]\nid = \"a\"\ncommand = [\"x\"]\nenv = { K = \"sub_k_hidden\" }\n";
    let config = read_client_file(&dir.file(good)).unwrap();
    let debug = format!("{config:?}");
    assert!(!debug.contains("sub_k_hidden"), "{debug}");
    // Errors quote neither the line nor the value.
    for text in [
        "token = \"sub_k_hidden\n",
        "token = sub_k_hidden\n",
        "token = [\"sub_k_hidden\"]\n",
        "token = \"sub_k_hidden\" x\n",
        "token = \"sub_k_hidden\"\ntoken = \"sub_k_hidden\"\n",
        "token = \"sub_k_hidden\\q\"\n",
        "[transcript]\nkey = { a = \"sub_k_hidden\" }\n",
        "[[local.agents]]\nid = \"a\"\ncommand = [\"x\"]\nenv = [\"sub_k_hidden\"]\n",
        "[[local.agents]]\nid = \"a\"\ncommand = [\"x\"]\nenv = { K = [\"sub_k_hidden\"] }\n",
    ] {
        let error = dir.error(text);
        assert!(!error.contains("sub_k_hidden"), "{error}");
    }
}

#[cfg(unix)]
#[test]
fn the_file_holding_the_token_is_private() {
    use std::os::unix::fs::PermissionsExt;
    let mode = |p: &std::path::Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
    let dir = Dir::new();
    let path = dir.0.path().join("a/b/config.toml");
    write_client(&path, &ClientConfig::default()).unwrap();
    assert_eq!(mode(&path), 0o600);
    assert_eq!(mode(&dir.0.path().join("a")), 0o700);
    assert_eq!(mode(&dir.0.path().join("a/b")), 0o700);
    // A file opened up by hand is closed again by the next save.
    fs::set_permissions(&path, fs::Permissions::from_mode(0o644)).unwrap();
    update_client(&path, |c| c.server = "x".into()).unwrap();
    assert_eq!(mode(&path), 0o600);
}

#[test]
fn tui_fields_are_optional_and_unknown_settings_are_not_dropped() {
    let dir = Dir::new();
    let path = dir.file("[policy]\nshell='deny'\n");
    let tui = read_client_file(&path).unwrap().tui;
    assert_eq!(tui.theme, None);
    assert_eq!(tui.notify, None);
    assert_eq!(tui.layout, None);
    assert_eq!(tui.auto_update, None);
    update_client(&path, |c| c.default_agent = "codex".into()).unwrap();
    assert!(!fs::read_to_string(&path).unwrap().contains("[tui]"));
    update_client(&path, |c| {
        c.tui.theme = Some(TuiTheme::Light);
        c.tui.notify = Some(false);
        c.tui.layout = Some(TuiLayout::Compact);
        c.tui.auto_update = Some(false);
    })
    .unwrap();
    let saved = read_client_file(&path).unwrap();
    assert_eq!(saved.tui.theme, Some(TuiTheme::Light));
    assert_eq!(saved.tui.notify, Some(false));
    assert_eq!(saved.tui.layout, Some(TuiLayout::Compact));
    assert_eq!(saved.tui.auto_update, Some(false));
    assert_eq!(saved.policy.shell, ShellPolicy::Deny);
    let error = dir.error("[tui]\nnotifiy=true\n");
    assert!(error.contains("tui.notifiy"), "{error}");
}
#[test]
fn environment_identity_switch_never_inherits_cloud_sync() {
    let dir = Dir::new();
    let path =
        dir.file("server = \"wss://one\"\ntoken = \"sub_k_one\"\n[transcript]\nsync = true\n");
    let load = |server: &str, key: &str| {
        load_client_with(&path, |name| match name {
            "SUB2AGENT_SERVER" => Some(server.into()),
            "SUB2AGENT_TOKEN" => Some(key.into()),
            _ => None,
        })
        .unwrap()
    };
    let switched = load("wss://two", "");
    assert!(switched.token.is_empty());
    assert!(!switched.transcript.sync);
    let switched = load("", "sub_k_two");
    assert!(!switched.transcript.sync);
    assert_eq!(switched.token.expose(), "sub_k_two");
    assert!(load("wss://one", "sub_k_one").transcript.sync);
}

/// A config of an older version holds the archive's key: it still loads,
/// syncs nothing, and the next write leaves the key out.
#[test]
fn a_transcript_key_of_an_older_version_is_dropped() {
    let dir = Dir::new();
    let path = dir.file("token = \"sub_k_one\"\n[transcript]\nkey = \"old-secret\"\n");
    let config = read_client_file(&path).unwrap();
    assert!(!config.transcript.sync);
    update_client(&path, |c| c.default_agent = "codex".into()).unwrap();
    assert!(!fs::read_to_string(&path).unwrap().contains("old-secret"));
}
