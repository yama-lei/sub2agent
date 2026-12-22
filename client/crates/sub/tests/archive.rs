//! Login and transcript sync across separate local profiles against a loopback server.
#![cfg(unix)]
#![allow(clippy::unwrap_used, clippy::expect_used)]

#[allow(dead_code)]
#[path = "../../remote/tests/remote/server.rs"]
mod server;

use std::io::Write;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Output, Stdio};

use server::{Server, pty};

const SID_A: &str = "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a";
const SID_B: &str = "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f";
const NOTHING: &str = "Nothing to upload: the archive has every local session of this project.\n";

/// One machine: its home folder and a project folder in it.
struct Machine {
    home: PathBuf,
    project: PathBuf,
}

impl Machine {
    fn new(server: &Server, name: &str) -> Machine {
        let home = server.path(name);
        let project = home.join("project");
        std::fs::create_dir_all(&project).unwrap();
        Machine { home, project }
    }

    /// A local claude session of the project, as claude writes it.
    fn session(&self, sid: &str, prompt: &str) {
        let real = self.project.canonicalize().unwrap();
        // claude's folder name: every other character a dash.
        let key: String = (real.to_str().unwrap().chars())
            .map(|c| if c.is_ascii_alphanumeric() { c } else { '-' })
            .collect();
        let dir = self.home.join(".claude/projects").join(key);
        std::fs::create_dir_all(&dir).unwrap();
        let line = format!(
            "{{\"type\":\"user\",\"message\":{{\"role\":\"user\",\"content\":\"{prompt}\"}},\"cwd\":{:?}}}\n",
            real.display().to_string()
        );
        std::fs::write(dir.join(format!("{sid}.jsonl")), line.repeat(3)).unwrap();
    }

    /// Runs the client with `stdin` piped in.
    fn run(&self, program: &Path, args: &[&str], stdin: &str) -> Output {
        let mut child = Command::new(program)
            .args(args)
            .env("HOME", &self.home)
            .env("XDG_CONFIG_HOME", self.home.join(".config"))
            .env("XDG_DATA_HOME", self.home.join(".local/share"))
            .env("TZ", "UTC")
            .env_remove("SUB2AGENT_TOKEN")
            .env_remove("SUB2AGENT_SERVER")
            .env_remove("SUB2AGENT_PROG")
            .current_dir(&self.project)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .unwrap();
        child
            .stdin
            .take()
            .unwrap()
            .write_all(stdin.as_bytes())
            .unwrap();
        child.wait_with_output().unwrap()
    }

    fn sync(&self, program: &Path, config: &Path, yes: bool) -> Output {
        let mut args = vec!["sync", "--config", config.to_str().unwrap()];
        args.extend(["--cwd", self.project.to_str().unwrap()]);
        if yes {
            args.push("--yes");
        }
        self.run(program, &args, "")
    }
}

fn rust_client() -> &'static Path {
    Path::new(env!("CARGO_BIN_EXE_sub-next"))
}

fn text(bytes: &[u8]) -> String {
    String::from_utf8_lossy(bytes).into_owned()
}

/// What the program said, its name taken out.
fn said(output: &Output, program: &Path) -> String {
    let name = program.file_name().unwrap().to_str().unwrap();
    text(&output.stderr).replace(&format!("{name} "), "PROG ")
}

fn init_and_login(machine: &Machine, program: &Path, server: &Server, config: &Path) {
    let config_arg = config.to_str().unwrap();
    let init = machine.run(
        program,
        &["init", "--config", config_arg, "--server", &server.url],
        "",
    );
    assert!(init.status.success(), "{}", text(&init.stderr));
    let wrote = format!("Wrote 0600 client config to {config_arg}\n");
    assert_eq!(text(&init.stdout), wrote);
    // The key by itself, as a user pastes it.
    let token = ["--token", &server.key];
    let init = machine.run(
        program,
        &[&["init", "--config", config_arg][..], &token].concat(),
        "",
    );
    assert!(init.status.success(), "{}", text(&init.stderr));

    let login = machine.run(
        program,
        &["login", "--config", config_arg],
        &format!("{}\n", server.password),
    );
    assert!(login.status.success(), "{}", text(&login.stderr));
    assert_eq!(
        text(&login.stderr),
        format!(
            "Portal password: Transcript key saved to {config_arg}: \
             this project's sessions now sync with the server.\n"
        )
    );
    let mode = std::fs::metadata(config).unwrap().permissions().mode() & 0o777;
    assert_eq!(mode, 0o600, "{}", config.display());
}

#[test]
fn separate_profiles_share_the_archive_key_and_skip_duplicate_uploads() {
    let script = "import sys\n";
    let Some(server) = Server::start(&[pty("claude", script)]) else {
        return;
    };
    let rust = rust_client();

    let first = Machine::new(&server, "first");
    let first_config = first.home.join("first.toml");
    init_and_login(&first, rust, &server, &first_config);
    first.session(SID_A, "fix the parser");
    let listed = first.sync(rust, &first_config, false);
    assert!(!listed.status.success());
    assert!(said(&listed, rust).ends_with("PROG sync: not a terminal: pass --yes to upload\n"));
    let pushed = first.sync(rust, &first_config, true);
    assert!(pushed.status.success(), "{}", text(&pushed.stderr));
    assert!(text(&pushed.stderr).ends_with(&format!("[1/1] {SID_A}  done\n")));
    assert_eq!(text(&first.sync(rust, &first_config, true).stderr), NOTHING);

    let second = Machine::new(&server, "second");
    let second_config = second.home.join("second.toml");
    init_and_login(&second, rust, &server, &second_config);
    let keys = [&first_config, &second_config].map(|p| sub_wire::config::load_client(p).unwrap());
    assert_eq!(
        keys[0].transcript.key, keys[1].transcript.key,
        "one password, one key"
    );
    second.session(SID_B, "add a test");
    let pushed = second.sync(rust, &second_config, true);
    assert!(pushed.status.success(), "{}", text(&pushed.stderr));
    assert!(text(&pushed.stderr).ends_with(&format!("[1/1] {SID_B}  done\n")));
    assert_eq!(
        text(&second.sync(rust, &second_config, true).stderr),
        NOTHING
    );
}

/// Login reads no password from an empty stdin and changes nothing.
#[test]
fn login_without_a_password_keeps_the_config() {
    let Some(server) = Server::start(&[pty("claude", "import sys\n")]) else {
        return;
    };
    let machine = Machine::new(&server, "m");
    let program = rust_client();
    let config = machine.home.join("c.toml");
    let path = config.to_str().unwrap();
    let init = machine.run(
        program,
        &["init", "--config", path, "--server", &server.url],
        "",
    );
    assert!(init.status.success());
    let before = std::fs::read(&config).unwrap();
    let login = machine.run(program, &["login", "--config", path], "");
    assert_eq!(login.status.code(), Some(1));
    assert_eq!(
        said(&login, program),
        "Portal password: PROG login: no password read\n"
    );
    assert_eq!(std::fs::read(&config).unwrap(), before);
}
