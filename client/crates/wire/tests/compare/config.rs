use std::collections::BTreeMap;
use std::ffi::OsString;
use std::fs;
use std::path::Path;

use pretty_assertions::assert_eq;
use sub_wire::config::{load_client, load_client_with, write_client};

use crate::go::{self, Go, Random, Request};

/// Loads `text` on both sides. Both refuse it, or both write the same file.
fn check(go: &mut Go, dir: &Path, text: &[u8], env: &BTreeMap<&str, &str>) -> bool {
    let file = |name: &str| dir.join(name).to_str().unwrap().to_owned();
    let (path, go_out, rust_out) = (file("in.toml"), file("go.toml"), file("rust.toml"));
    fs::write(&path, text).unwrap();
    let go_result = go.ask(&Request {
        op: "config",
        path: &path,
        out: &go_out,
        env: env.clone(),
        ..Request::default()
    });
    let rust_result = load_client_with(Path::new(&path), |name| env.get(name).map(OsString::from));
    let shown = String::from_utf8_lossy(text);
    match (go_result, rust_result) {
        (Err(_), Err(_)) => return false,
        (Ok(_), Ok(config)) => write_client(Path::new(&rust_out), &config).unwrap(),
        (go, rust) => panic!("{shown}\n  go: {go:?}\nrust: {rust:?}"),
    }
    let ours = fs::read_to_string(&rust_out).unwrap();
    // Go keeps an empty add_dirs; it means the same as none.
    let theirs = fs::read_to_string(&go_out)
        .unwrap()
        .replace("  add_dirs = []\n", "");
    assert_eq!(theirs, ours, "{shown}");
    // What was written loads again as the same configuration.
    let again = load_client(Path::new(&rust_out)).unwrap();
    write_client(Path::new(&path), &again).unwrap();
    assert_eq!(fs::read_to_string(&path).unwrap(), ours);
    true
}

const FULL: &str = r##"# every key
server = "wss://gw.example.com/v1/session"
token = 'sub_k_\x'
default_agent = "codex"
default_mode = "acp"
keepalive = "1m30s"

[policy]
shell = "deny"
deny_paths = ["~/.ssh", "/a \"b\" \\ \t\u0001\u007f é"]
add_dirs = ["/x"]
mode = "local-single"
accept_edits_in_cwd = true
allow_prefixes = ["go test"]

[tools]
profile = "claude"
bridge_local_mcp = false

[project]
sync_instructions = false
sync_skills = false
sync_safe_settings = false
run_local_hooks = false

[transcript]
mirror_local = false
rewrite_tool_names = false
sync = true

[terminal]
predict = "never"

[[local.agents]]
id = "gemini"
name = "Gemini"
command = ["gemini", "--experimental-acp"]
translate = "codex"
prompt = ["image", "audio", "embedded_context"]
env = { GEMINI_X = "1", "odd key" = "v", "" = "e", "é" = "" }

[[local.agents]]
id = "codex"
disabled = true

[[local.agents]]
id = "x-Y_9"
command = [""]
[local.agents.env]
A = """
multi
line"""
"##;

#[test]
fn files_load_and_are_written_the_same() {
    let Some(mut go) = go::start() else {
        return;
    };
    let dir = tempfile::tempdir().unwrap();
    let none = BTreeMap::new();
    let agent = |rest: &str| format!("[[local.agents]]\nid = \"a\"\ncommand = [\"x\"]\n{rest}\n");
    let good = [
        FULL.to_owned(),
        FULL.replace('\n', "\r\n"),
        String::new(),
        "\u{feff}server = \"x\"\n".into(),
        "server = \"\"\ntoken = \"\"\ndefault_mode = \"whatever\"\nkeepalive = \"soon\"\n".into(),
        "SERVER = \"x\"\n[Policy]\nShell = \"deny\"\n".into(),
        "[policy]\ndeny_paths = []\nadd_dirs = []\n".into(),
        "policy.shell = \"deny\"\npolicy.deny_paths = [\"a\"]\n".into(),
        "policy = { shell = \"deny\" }\n".into(),
        "[local]\n".into(),
        "[local]\nagents = []\n".into(),
        "[local]\nagents = [{ id = \"a\", disabled = true }]\n".into(),
        agent("env = {}"),
        agent("prompt = []"),
    ];
    for text in &good {
        assert!(check(&mut go, dir.path(), text.as_bytes(), &none), "{text}");
    }
    let long_id = format!(
        "[[local.agents]]\nid = \"{}\"\ndisabled = true\n",
        "a".repeat(65)
    );
    let bad = [
        "[policy]\ndeny_path = [\"~/secrets\"]\n".to_owned(),
        "servr = \"x\"\n".into(),
        "[unknown]\n".into(),
        "[unknown.table]\na = 1\n".into(),
        "[terminal]\npredict = \"sometimes\"\n".into(),
        "[terminal]\npredict = \"\"\n".into(),
        "[policy]\nshell = \"ask\"\n".into(),
        "[policy]\nshell = \"\"\n".into(),
        "[policy]\nshell = \"Deny\"\n".into(),
        "[policy]\nmode = 1\n".into(),
        "[policy]\naccept_edits_in_cwd = \"yes\"\n".into(),
        "[policy]\ndeny_paths = \"~/.ssh\"\n".into(),
        "[policy]\ndeny_paths = [1]\n".into(),
        "[policy]\ndeny_paths = [\"a\", 1]\n".into(),
        "policy = \"x\"\n".into(),
        "[[policy]]\nshell = \"deny\"\n".into(),
        "server = 1\n".into(),
        "server = true\n".into(),
        "server = 2026-12-20\n".into(),
        "server = [\"x\"]\n".into(),
        "[tools]\nbridge_local_mcp = 1\n".into(),
        "[tools]\nbridge_local_mcp = \"true\"\n".into(),
        "server = \"a\"\nserver = \"b\"\n".into(),
        "[tools]\n[tools]\n".into(),
        "server = \n".into(),
        "server = \"x\n".into(),
        "server = \"\\q\"\n".into(),
        "server = \"x\0\"\n".into(),
        "= 1\n".into(),
        "local = 1\n".into(),
        "[local]\nagents = \"x\"\n".into(),
        "[local]\nagents = [1]\n".into(),
        "[[local.agents]]\n".into(),
        "[[local.agents]]\nid = \"a b\"\ncommand = [\"x\"]\n".into(),
        "[[local.agents]]\nid = \"x\"\n".into(),
        format!("{0}{0}", agent("")),
        agent("translate = \"gemini\""),
        agent("prompt = [\"video\"]"),
        agent("env = { A = 1 }"),
        agent("extra = 1"),
        long_id,
    ];
    for text in &bad {
        assert!(
            !check(&mut go, dir.path(), text.as_bytes(), &none),
            "{text}"
        );
    }
    assert!(!check(&mut go, dir.path(), b"server = \"\xff\"\n", &none));

    let env = BTreeMap::from([("SUB2AGENT_SERVER", "wss://env"), ("SUB2AGENT_TOKEN", "t")]);
    assert!(check(&mut go, dir.path(), FULL.as_bytes(), &env));
    let empty = BTreeMap::from([("SUB2AGENT_SERVER", ""), ("SUB2AGENT_TOKEN", "")]);
    assert!(check(&mut go, dir.path(), FULL.as_bytes(), &empty));
}

/// Values and lines at random, within TOML 1.0.
#[test]
fn random_files_load_the_same() {
    let Some(mut go) = go::start() else {
        return;
    };
    let dir = tempfile::tempdir().unwrap();
    let mut random = Random(8);
    let sections: [(&str, &[&str]); 7] = [
        (
            "",
            &[
                "server",
                "token",
                "default_agent",
                "default_mode",
                "keepalive",
            ],
        ),
        (
            "[policy]",
            &[
                "shell",
                "deny_paths",
                "add_dirs",
                "mode",
                "allow_prefixes",
                "denypaths",
            ],
        ),
        ("[tools]", &["profile", "bridge_local_mcp"]),
        (
            "[project]",
            &[
                "sync_instructions",
                "sync_skills",
                "sync_safe_settings",
                "run_local_hooks",
            ],
        ),
        (
            "[transcript]",
            &["mirror_local", "rewrite_tool_names", "sync"],
        ),
        ("[terminal]", &["predict"]),
        (
            "[[local.agents]]",
            &["name", "translate", "prompt", "disabled"],
        ),
    ];
    let words = [
        "\"allow\"",
        "\"deny\"",
        "\"never\"",
        "\"codex\"",
        "\"\"",
        "'lit\\eral'",
        "\"\"\"\na\\\n   b\"\"\"",
        "'''x'''",
        "\"\\U0001F600\\n\"",
    ];
    let mut loaded = 0;
    for _ in 0..3000 {
        let mut text = String::new();
        for (header, keys) in &sections {
            if random.below(3) > 0 {
                continue;
            }
            text.push_str(header);
            text.push('\n');
            if header.starts_with("[[") {
                text.push_str("id = \"a\"\ncommand = [\"x\"]\n");
            }
            for key in *keys {
                if random.below(2) > 0 {
                    continue;
                }
                // Mostly the right type, so that many files load.
                let value = match (random.below(12), *key) {
                    (0, _) => random
                        .pick(&["1", "1.5", "{ a = 1 }", "[]", "true", "\"x\"", "1979-05-27"])
                        .to_owned(),
                    (_, "deny_paths" | "add_dirs" | "allow_prefixes" | "denypaths") => {
                        format!("[{}, {}]", random.pick(&words), random.pick(&words))
                    }
                    (_, "prompt") => "[\n \"image\", # c\n]".into(),
                    (_, "shell") => random.pick(&["\"allow\"", "\"deny\""]).to_owned(),
                    (_, "predict") => random.pick(&["\"always\"", "'never'"]).to_owned(),
                    (_, "translate") => "\"codex\"".into(),
                    (_, k)
                        if k.contains("local")
                            || k.starts_with("sync")
                            || k == "disabled"
                            || k.starts_with("rewrite") =>
                    {
                        random.pick(&["true", "false"]).to_owned()
                    }
                    _ => random.pick(&words).to_owned(),
                };
                text.push_str(&format!("{key} = {value}\n"));
            }
        }
        loaded += usize::from(check(
            &mut go,
            dir.path(),
            text.as_bytes(),
            &BTreeMap::new(),
        ));
    }
    assert!((500..2900).contains(&loaded), "{loaded}");
}

/// Files the TOML library of Go alone would misread: both must refuse them.
#[test]
fn files_go_once_misread_are_refused() {
    let Some(mut go) = go::start() else {
        return;
    };
    let dir = tempfile::tempdir().unwrap();
    for text in [
        "[[local.agents]]\nid = \"a\"\ncommand = [\"x\"]\nenv = \"A=1\"\n",
        "[policy]\nshell = \"deny\"\nShell = \"allow\"\n",
        "[policy]\nshell = \"deny\"\n[Policy]\nshell = \"allow\"\n",
    ] {
        let loaded = check(&mut go, dir.path(), text.as_bytes(), &BTreeMap::new());
        assert!(!loaded, "{text}");
    }
}

/// The staged Go client accepted [tui] while the Rust client refused the
/// same file, preventing an upgrade. Compare writes as well as loads.
#[test]
fn tui_preferences_survive_client_upgrade_and_rollback() {
    let Some(mut go) = go::start() else {
        return;
    };
    let dir = tempfile::tempdir().unwrap();
    for (text, expected) in [
        ("[tui]\ntheme='dark'\nnotify=true", true),
        ("[tui]\ntheme='light'", true),
        ("[TUI]\nTheme='none'\nNotify=false", true),
        ("[tui]\nnotify=false", true),
        ("[tui]", true),
        ("tui = 'dark'", false),
        ("TUI = 'dark'", false),
        ("[tui]\ntheme='typo'", false),
        ("[tui]\nnotify=1", false),
        ("[tui]\ntheme='dark'\nTHEME='light'", false),
        ("[tui]\nnotify=true\n[policy]\nshell='ask'", false),
    ] {
        // FULL ends inside a local agent's env table. Keep top-level keys at
        // the start of the file so they are not read as agent variables.
        let file = if text.starts_with('[') {
            format!("{FULL}\n{text}\n")
        } else {
            text.to_owned()
        };
        assert_eq!(
            check(&mut go, dir.path(), file.as_bytes(), &BTreeMap::new()),
            expected,
            "{text}"
        );
    }
}
