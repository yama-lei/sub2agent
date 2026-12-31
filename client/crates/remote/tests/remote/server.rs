//! A real `sub2agentd` on loopback with one user and its own home folder.

use std::io::Write;
use std::net::TcpListener;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Output, Stdio};
use std::sync::OnceLock;
use std::sync::atomic::{AtomicU16, Ordering};
use std::time::{Duration, Instant};

use sub_remote::{Event, Events, Network, Options};
use sub_wire::Secret;
use sub_wire::config::ClientConfig;
use tempfile::TempDir;

pub struct Server {
    /// `ws://127.0.0.1:port`.
    pub url: String,
    pub address: String,
    pub key: String,
    /// The user's one-time portal password.
    pub password: String,
    pub dir: TempDir,
    keepalive: String,
    child: Child,
}

impl Drop for Server {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

/// The server's program, or `None` after saying so when there is no Go.
pub fn binary() -> Option<&'static Path> {
    static BUILT: OnceLock<Option<PathBuf>> = OnceLock::new();
    BUILT.get_or_init(build).as_deref()
}

fn build() -> Option<PathBuf> {
    // A released server, for the test between versions.
    if let Some(exe) = std::env::var_os("SUB_TEST_SERVER") {
        return Some(exe.into());
    }
    if let Err(e) = Command::new("go").arg("version").output() {
        let message = format!("cannot run `go` ({e}): nothing was tested against the server");
        assert!(
            std::env::var("CI").as_deref() != Ok("true"),
            "{message}; install Go in this CI job"
        );
        // Past the test harness, which hides the output of passing tests.
        let text = format!("\nWARNING: {message}\n");
        std::io::stderr().write_all(text.as_bytes()).unwrap();
        return None;
    }
    let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../..");
    let exe = Path::new(env!("CARGO_TARGET_TMPDIR")).join("sub2agentd");
    let built = Command::new("go")
        .current_dir(root)
        .args(["build", "-o"])
        .arg(&exe)
        .arg("./cmd/sub2agentd")
        .status()
        .unwrap();
    assert!(built.success(), "sub2agentd does not build");
    Some(exe)
}

/// A vendor CLI: its agent name, its Python source, and whether it speaks
/// ACP. `SERVER_BIN` and `DIR` in the source stand for the server's program
/// and folder, as Python strings.
pub struct Agent<'a> {
    pub name: &'a str,
    pub script: &'a str,
    pub acp: bool,
}

pub fn pty<'a>(name: &'a str, script: &'a str) -> Agent<'a> {
    let acp = false;
    Agent { name, script, acp }
}

impl Server {
    pub fn start(agents: &[Agent]) -> Option<Server> {
        Self::start_with(agents, "8m")
    }

    pub fn start_with(agents: &[Agent], idle: &str) -> Option<Server> {
        Self::start_keepalive(agents, idle, "100ms")
    }

    /// With a longer keepalive: the server drops a client that has not read
    /// a frame within three of them, and unoptimised tests decode a large
    /// frame slower than 300 ms.
    pub fn start_keepalive(agents: &[Agent], idle: &str, keepalive: &str) -> Option<Server> {
        Self::start_with_engine(agents, idle, keepalive, "none")
    }

    pub fn start_with_engine(
        agents: &[Agent],
        idle: &str,
        keepalive: &str,
        engine: &str,
    ) -> Option<Server> {
        Self::start_config(agents, idle, keepalive, engine, "")
    }

    /// `extra` goes to the top of the server's config.
    pub fn start_config(
        agents: &[Agent],
        idle: &str,
        keepalive: &str,
        engine: &str,
        extra: &str,
    ) -> Option<Server> {
        Self::start_slots(agents, idle, keepalive, engine, extra, 4)
    }

    /// Each agent's only account takes `slots` sessions.
    pub fn start_slots(
        agents: &[Agent],
        idle: &str,
        keepalive: &str,
        engine: &str,
        extra: &str,
        slots: u32,
    ) -> Option<Server> {
        let program = binary()?;
        let dir = tempfile::tempdir().unwrap();
        let at = |name: &str| dir.path().join(name);
        let (mut binaries, mut acp_binaries) = (String::new(), String::new());
        for agent in agents {
            let script = agent
                .script
                .replace("SERVER_BIN", &format!("{program:?}"))
                .replace("DIR", &format!("{:?}", dir.path()));
            let file = write_script(dir.path(), agent.name, &script);
            let (name, file) = (agent.name, file.to_str().unwrap());
            binaries += &format!("{name} = {file:?}\n");
            if agent.acp {
                acp_binaries += &format!("{name} = {file:?}\n");
            }
        }
        let address = free_port();
        let config = format!(
            "{extra}\nlisten = {address:?}\ndata_dir = {:?}\nidle_hibernate = {idle:?}\n\
             keepalive = {keepalive:?}\nquota_after_use = \"off\"\n\
             [admin]\nlisten = \"\"\n[database]\ndriver = \"sqlite\"\ndsn = {:?}\n\
             [security]\nmaster_key_file = {:?}\n[sandbox]\nengine = {engine:?}\n\
             [binaries]\n{binaries}[acp_binaries]\n{acp_binaries}",
            at("data"),
            at("db.sqlite"),
            at("master.key"),
        );
        std::fs::write(at("server.toml"), config).unwrap();
        std::fs::create_dir(at("server-home")).unwrap();

        let command = |args: &[&str]| {
            let mut command = Command::new(program);
            command
                .args(args)
                .arg("--config")
                .arg(at("server.toml"))
                .env("HOME", at("server-home"))
                .env_remove("XDG_CONFIG_HOME")
                .env_remove("XDG_DATA_HOME");
            command
        };
        for agent in agents {
            let (name, account) = (agent.name, format!("{}-1", agent.name));
            run(
                command(&["account", "add", "--agent", name, "--name", &account])
                    .args(["--concurrency", &slots.to_string()]),
            );
        }
        let names: Vec<&str> = agents.iter().map(|a| a.name).collect();
        let made = run(command(&["user", "create", "--name", "tester"])
            .args(["--agents", &names.join(","), "--budget", "10"])
            .args(["--email", "tester@example.com"]));
        let made = String::from_utf8(made.stdout).unwrap();
        let key = made
            .lines()
            .map(str::trim)
            .find(|l| l.starts_with("sub_k_"));
        let password = one_time_password(&made);

        let log = std::fs::File::create(at("server.log")).unwrap();
        let child = command(&["serve"])
            .stdout(Stdio::null())
            .stderr(log)
            .spawn()
            .unwrap();
        let server = Server {
            url: format!("ws://{address}"),
            key: key.unwrap().into(),
            password,
            address,
            dir,
            keepalive: keepalive.into(),
            child,
        };
        server.listens();
        Some(server)
    }

    fn listens(&self) {
        let deadline = Instant::now() + Duration::from_secs(20);
        while std::net::TcpStream::connect(&self.address).is_err() {
            assert!(Instant::now() < deadline, "sub2agentd does not listen");
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    /// Every session of the old process is gone.
    #[allow(dead_code)]
    pub fn restart(&mut self) {
        self.stop();
        let log = std::fs::File::create(self.path("server.log")).unwrap();
        self.child = Command::new(binary().unwrap())
            .args(["serve", "--config"])
            .arg(self.path("server.toml"))
            .env("HOME", self.path("server-home"))
            .env_remove("XDG_CONFIG_HOME")
            .env_remove("XDG_DATA_HOME")
            .stdout(Stdio::null())
            .stderr(log)
            .spawn()
            .unwrap();
        self.listens();
    }

    /// `sub2agentd user password`: a new one-time password, as a
    /// reset in the portal gives.
    pub fn reset_password(&mut self) {
        let program = binary().unwrap();
        let made = run(Command::new(program)
            .args(["user", "password", "--config"])
            .arg(self.path("server.toml"))
            .arg("tester")
            .env("HOME", self.path("server-home")));
        self.password = one_time_password(&String::from_utf8(made.stdout).unwrap());
    }

    /// `sub2agentd account enable|disable`.
    #[allow(dead_code)]
    pub fn account(&self, op: &str, name: &str) {
        run(Command::new(binary().unwrap())
            .args(["account", op, "--config"])
            .arg(self.path("server.toml"))
            .arg(name)
            .env("HOME", self.path("server-home")));
    }

    pub fn stop(&mut self) {
        self.child.kill().unwrap();
        self.child.wait().unwrap();
    }

    pub fn path(&self, name: &str) -> PathBuf {
        self.dir.path().join(name)
    }

    /// A client's settings for this server.
    pub fn config(&self) -> ClientConfig {
        ClientConfig {
            server: self.url.clone(),
            token: Secret::new(self.key.clone()),
            keepalive: self.keepalive.clone(),
            ..ClientConfig::default()
        }
    }

    /// A session of `agent` in the folder `local`, with the home `home`.
    pub fn options(&self, agent: &str) -> Options {
        for folder in ["local", "home"] {
            std::fs::create_dir_all(self.path(folder)).unwrap();
        }
        Options {
            home: Some(self.path("home")),
            config_path: Some(self.path("client.toml")),
            network: Network::new(|_| None, Vec::new()),
            ..Options::new(agent, self.path("local"))
        }
    }
}

fn one_time_password(said: &str) -> String {
    let (_, rest) = said.split_once("one-time password ").unwrap();
    rest.split_whitespace().next().unwrap().to_string()
}

/// A port free a moment ago, below the range the system hands out: the
/// relays of other tests cannot take it before the server does.
fn free_port() -> String {
    static NEXT: AtomicU16 = AtomicU16::new(0);
    let start = 20000 + (std::process::id() % 500) as u16 * 20;
    let _ = NEXT.compare_exchange(0, start, Ordering::SeqCst, Ordering::SeqCst);
    loop {
        let address = format!("127.0.0.1:{}", NEXT.fetch_add(1, Ordering::SeqCst));
        if TcpListener::bind(&address).is_ok() {
            return address;
        }
    }
}

fn run(command: &mut Command) -> Output {
    let output = command.output().unwrap();
    let error = String::from_utf8_lossy(&output.stderr);
    assert!(output.status.success(), "{command:?}: {error}");
    output
}

pub fn write_script(dir: &Path, name: &str, source: &str) -> PathBuf {
    use std::os::unix::fs::PermissionsExt;
    let path = dir.join(name);
    std::fs::write(&path, format!("#!/usr/bin/env python3\n{source}")).unwrap();
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
    path
}

/// Collects a session's events, so a test can wait for one and look back at
/// all of them.
pub struct Watch {
    events: Events,
    pub output: String,
    pub notices: Vec<String>,
}

impl Watch {
    pub fn new(events: Events) -> Watch {
        Watch {
            events,
            output: String::new(),
            notices: Vec::new(),
        }
    }

    /// The next event that is neither output nor a notice.
    pub async fn event(&mut self) -> Event {
        loop {
            match self.next().await {
                Event::Output(_) | Event::Notice(_) => {}
                event => return event,
            }
        }
    }

    pub async fn until_output(&mut self, text: &str) {
        while !self.output.contains(text) {
            let event = self.next().await;
            assert!(
                !matches!(event, Event::Ended(_)),
                "{event:?}: {}",
                self.output
            );
        }
    }

    async fn next(&mut self) -> Event {
        let next = tokio::time::timeout(Duration::from_secs(20), self.events.next());
        let event = next.await.expect("no event for 20 s").expect("no event");
        match &event {
            Event::Output(bytes) => self.output += &String::from_utf8_lossy(bytes),
            Event::Notice(text) => self.notices.push(text.clone()),
            _ => {}
        }
        event
    }
}
