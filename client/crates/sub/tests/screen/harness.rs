//! Runs the real `sub-next` in a real PTY and reads its screen through a
//! terminal emulator.

use std::io::{Read, Write};
use std::num::NonZeroU16;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Arc, Condvar, Mutex, MutexGuard, OnceLock, PoisonError};
use std::time::{Duration, Instant};

use portable_pty::{Child, CommandBuilder, MasterPty, PtySize, SlavePty, native_pty_system};
use serde_json::Value;

const TIMEOUT: Duration = Duration::from_secs(45);
/// Longer than a new dialog ignores keys.
const DIALOG_OPENS: Duration = Duration::from_millis(800);

type Shared = Arc<(Mutex<vt100::Parser<Seen>>, Condvar)>;

/// A failed assertion poisons the lock, but the screen itself stays sound.
fn locked(screen: &Shared) -> MutexGuard<'_, vt100::Parser<Seen>> {
    screen.0.lock().unwrap_or_else(PoisonError::into_inner)
}

const FRAME_BEGINS: &str = "\x1b[?2026h";
const FRAME_ENDS: &str = "\x1b[?2026l";

/// Output, frame by frame, as a terminal with synchronized updates shows it.
#[derive(Default)]
struct Frames {
    held: Vec<u8>,
}

impl Frames {
    /// Takes more output and gives back what may be shown by now.
    fn whole(&mut self, bytes: &[u8]) -> Vec<u8> {
        self.held.extend_from_slice(bytes);
        let find = |from: usize, what: &str| {
            let rest = &self.held[from..];
            let at = rest.windows(what.len()).position(|w| w == what.as_bytes());
            at.map(|at| from + at)
        };
        let mut done = 0;
        let ready = loop {
            let Some(begins) = find(done, FRAME_BEGINS) else {
                // The beginning of a frame may itself be cut in two.
                let cut = (1..FRAME_BEGINS.len())
                    .rev()
                    .find(|n| self.held[done..].ends_with(&FRAME_BEGINS.as_bytes()[..*n]));
                break self.held.len() - cut.unwrap_or(0);
            };
            let Some(ends) = find(begins, FRAME_ENDS) else {
                break begins;
            };
            done = ends + FRAME_ENDS.len();
        };
        self.held.drain(..ready).collect()
    }
}

/// What the terminal was told besides the screen.
#[derive(Default)]
pub struct Seen {
    pub title: String,
    pub bells: usize,
    pub reports: Vec<String>,
}

impl vt100::Callbacks for Seen {
    fn unhandled_osc(&mut self, _: &mut vt100::Screen, params: &[&[u8]]) {
        if let [b"7501", report] = params {
            self.reports
                .push(String::from_utf8_lossy(report).into_owned());
        }
    }
    fn audible_bell(&mut self, _: &mut vt100::Screen) {
        self.bells += 1;
    }

    fn set_window_title(&mut self, _: &mut vt100::Screen, title: &[u8]) {
        self.title = String::from_utf8_lossy(title).into_owned();
    }
}

/// How to start `sub-next`, for tests that need more than a scenario.
pub struct Setup {
    /// `{dir}` in it becomes the folder the test runs in.
    pub scenario: Value,
    /// For `sub-next run`, before the agent.
    pub args: Vec<String>,
    pub env: Vec<(String, String)>,
    pub columns: u16,
    pub rows: u16,
}

impl Setup {
    pub fn new(scenario: Value) -> Self {
        Self {
            scenario,
            args: Vec::new(),
            env: Vec::new(),
            columns: 80,
            rows: 30,
        }
    }

    pub fn args(mut self, args: &[&str]) -> Self {
        self.args.extend(args.iter().map(ToString::to_string));
        self
    }

    pub fn start(self) -> App {
        self.start_in(tempfile::tempdir().expect("dir"))
    }

    /// Runs `agent` itself, such as `sub-next acp`, in place of the mock.
    pub fn run(self, dir: tempfile::TempDir, agent: &[String]) -> App {
        App::launch(dir, agent, &self)
    }

    pub fn start_in(self, dir: tempfile::TempDir) -> App {
        let mut agent = vec![mock_agent().display().to_string()];
        if !self.scenario.is_null() {
            let path = dir.path().join("scenario.json");
            let real = dir.path().canonicalize().expect("dir");
            let text = self.scenario.to_string();
            let text = text.replace("{dir}", &real.display().to_string());
            std::fs::write(&path, text).expect("scenario");
            agent.extend(["--scenario".to_string(), path.display().to_string()]);
        }
        // Leaves its process id behind, to see what becomes of it.
        let script = r#"echo $$ > agent.pid; exec "$0" "$@""#;
        let mut command = vec!["sh".to_string(), "-c".to_string(), script.to_string()];
        command.extend(agent);
        App::launch(dir, &command, &self)
    }

    /// Bare `sub-next`, which asks for an agent.
    pub fn start_bare(self, dir: tempfile::TempDir) -> App {
        let mut command = CommandBuilder::new(env!("CARGO_BIN_EXE_sub-next"));
        command.args(&self.args);
        App::spawn(dir, command, self.columns, self.rows, &self.env)
    }
}

pub struct App {
    screen: Shared,
    input: Box<dyn Write + Send>,
    child: Box<dyn Child + Send + Sync>,
    master: Box<dyn MasterPty + Send>,
    /// Kept open so that the terminal's settings can be read after the exit.
    _slave: Box<dyn SlavePty + Send>,
    pub dir: tempfile::TempDir,
    pub started: Instant,
    /// The terminal's settings before anyone changed them.
    settings: String,
}

/// The mock agent, built once in the profile of this test.
pub fn mock_agent() -> PathBuf {
    static AGENT: OnceLock<PathBuf> = OnceLock::new();
    AGENT
        .get_or_init(|| {
            let sub = Path::new(env!("CARGO_BIN_EXE_sub-next"));
            let mut cargo = Command::new(env!("CARGO"));
            cargo.args(["build", "--quiet", "-p", "sub-mock-agent"]);
            if sub.parent().is_some_and(|dir| dir.ends_with("release")) {
                cargo.arg("--release");
            }
            assert!(cargo.status().expect("cargo").success());
            sub.with_file_name("sub-mock-agent")
        })
        .clone()
}

impl App {
    /// The mock agent with a scenario; `Null` is its demo.
    pub fn mock(scenario: Value) -> Self {
        Self::sized(scenario, 80, 30)
    }

    pub fn sized(scenario: Value, columns: u16, rows: u16) -> Self {
        Setup {
            columns,
            rows,
            ..Setup::new(scenario)
        }
        .start()
    }

    /// The mock agent in `dir`, which may hold what an earlier run left,
    /// with more environment variables.
    pub fn mock_in(dir: tempfile::TempDir, scenario: Value, env: &[(&str, String)]) -> Self {
        let env = env
            .iter()
            .map(|(name, value)| ((*name).to_string(), value.clone()));
        Setup {
            env: env.collect(),
            ..Setup::new(scenario)
        }
        .start_in(dir)
    }

    pub fn start(dir: tempfile::TempDir, agent: &[String], columns: u16, rows: u16) -> Self {
        let setup = Setup {
            columns,
            rows,
            ..Setup::new(Value::Null)
        };
        Self::launch(dir, agent, &setup)
    }

    fn launch(dir: tempfile::TempDir, agent: &[String], setup: &Setup) -> Self {
        let mut command = CommandBuilder::new(env!("CARGO_BIN_EXE_sub-next"));
        command.arg("run");
        command.args(&setup.args);
        command.arg("--");
        command.args(agent);
        Self::spawn(dir, command, setup.columns, setup.rows, &setup.env)
    }

    /// An interactive shell with job control, in which `sub-next` is typed.
    pub fn in_shell() -> Self {
        let mut command = CommandBuilder::new("bash");
        command.args(["--norc", "--noprofile", "-i"]);
        command.env("PS1", "shell$ ");
        let dir = tempfile::tempdir().expect("dir");
        let mut app = Self::spawn(dir, command, 80, 30, &[]);
        app.see("shell$");
        let line = format!(
            "'{}' run -- '{}'\r",
            env!("CARGO_BIN_EXE_sub-next"),
            mock_agent().display(),
        );
        app.keys(&line);
        app
    }

    fn spawn(
        dir: tempfile::TempDir,
        mut command: CommandBuilder,
        columns: u16,
        rows: u16,
        env: &[(String, String)],
    ) -> Self {
        let size = PtySize {
            rows,
            cols: columns,
            ..PtySize::default()
        };
        let pty = native_pty_system().openpty(size).expect("pty");
        command.cwd(dir.path());
        command.env("TERM", "xterm-256color");
        // Never the settings of whoever runs the tests.
        command.env("SUB2AGENT_CONFIG", dir.path().join("config/config.toml"));
        command.env("XDG_STATE_HOME", dir.path().join("state"));
        // The Host lists what agents keep below the home.
        command.env("HOME", dir.path());
        command.env_remove("CLAUDE_CONFIG_DIR");
        command.env_remove("CODEX_HOME");
        // Never the clipboard of whoever runs the tests.
        for name in [
            "DISPLAY",
            "WAYLAND_DISPLAY",
            "TMUX",
            "SSH_CONNECTION",
            "NO_COLOR",
            "KITTY_WINDOW_ID",
            "TERM_PROGRAM",
        ] {
            command.env_remove(name);
        }
        command.env_remove("SUB2AGENT_SERVER");
        command.env_remove("SUB2AGENT_TOKEN");
        // Never the agents of whoever runs the tests: `/agent` would list them.
        command.env("PATH", path_without_agents());
        for (name, value) in env {
            command.env(name, value);
        }
        let mut output = pty.master.try_clone_reader().expect("reader");
        let settings = settings(&*pty.master);
        let input = pty.master.take_writer().expect("writer");
        let started = Instant::now();
        let child = pty.slave.spawn_command(command).expect("sub-next");

        let screen: Shared = Arc::new((
            Mutex::new(vt100::Parser::new_with_callbacks(
                NonZeroU16::new(rows).expect("rows"),
                NonZeroU16::new(columns).expect("columns"),
                0,
                Seen::default(),
            )),
            Condvar::new(),
        ));
        let shared = screen.clone();
        std::thread::spawn(move || {
            let mut bytes = [0; 65536];
            let mut frames = Frames::default();
            while let Ok(count @ 1..) = output.read(&mut bytes) {
                // Also after a failed assertion, which poisons the lock: on
                // macOS a process cannot end while its output is unread.
                locked(&shared).process(&frames.whole(&bytes[..count]));
                shared.1.notify_all();
            }
        });
        Self {
            screen,
            input,
            child,
            master: pty.master,
            _slave: pty.slave,
            dir,
            started,
            settings,
        }
    }

    /// Takes the folder, to start again in it.
    pub fn take_dir(&mut self) -> tempfile::TempDir {
        std::mem::replace(&mut self.dir, tempfile::tempdir().expect("dir"))
    }

    pub fn with<T>(&self, read: impl FnOnce(&vt100::Screen) -> T) -> T {
        read(locked(&self.screen).screen())
    }

    pub fn wait_for_report(&self, report: &str) {
        let screen = locked(&self.screen);
        let (screen, _) = self
            .screen
            .1
            .wait_timeout_while(screen, TIMEOUT, |p| {
                !p.callbacks().reports.iter().any(|r| r == report)
            })
            .unwrap_or_else(PoisonError::into_inner);
        let reports = &screen.callbacks().reports;
        assert!(reports.iter().any(|r| r == report), "{reports:?}");
    }

    pub fn seen<T>(&self, read: impl FnOnce(&Seen) -> T) -> T {
        read(locked(&self.screen).callbacks())
    }

    pub fn text(&self) -> String {
        self.with(|screen| screen.contents())
    }

    /// Waits for a screen that fits, and returns how long that took.
    #[track_caller]
    pub fn until(&self, what: &str, fits: impl Fn(&vt100::Screen) -> bool) -> Duration {
        let start = Instant::now();
        let mut screen = locked(&self.screen);
        while !fits(screen.screen()) {
            let left = TIMEOUT.saturating_sub(start.elapsed());
            assert!(
                !left.is_zero(),
                "never saw {what}; the screen:\n{}",
                screen.screen().contents()
            );
            let waited = self.screen.1.wait_timeout(screen, left);
            screen = waited.unwrap_or_else(PoisonError::into_inner).0;
        }
        start.elapsed()
    }

    #[track_caller]
    pub fn see(&self, text: &str) {
        self.until(&format!("{text:?}"), |screen| {
            screen.contents().contains(text)
        });
    }

    #[track_caller]
    pub fn gone(&self, text: &str) {
        self.until(&format!("no {text:?}"), |screen| {
            !screen.contents().contains(text)
        });
    }

    pub fn keys(&mut self, keys: &str) {
        self.input.write_all(keys.as_bytes()).expect("write");
        self.input.flush().expect("flush");
    }

    /// Types a message once there is a session.
    #[track_caller]
    pub fn send(&mut self, text: &str) {
        self.see("for shortcuts");
        self.keys(text);
        self.keys("\r");
    }

    /// Waits for a question and until it accepts answers.
    #[track_caller]
    pub fn question(&self, text: &str) {
        self.see(text);
        std::thread::sleep(DIALOG_OPENS);
        self.gone("one moment");
    }

    pub fn resize(&self, columns: u16, rows: u16) {
        let size = PtySize {
            rows,
            cols: columns,
            ..PtySize::default()
        };
        locked(&self.screen).screen_mut().set_size(
            NonZeroU16::new(rows).expect("rows"),
            NonZeroU16::new(columns).expect("columns"),
        );
        self.master.resize(size).expect("resize");
    }

    pub fn pid(&self) -> u32 {
        self.child.process_id().expect("pid")
    }

    /// The agent writes its pid when it starts, which can be after the
    /// screen already shows it starting on a busy machine.
    pub fn agent_pid(&self) -> u32 {
        let path = self.dir.path().join("agent.pid");
        let deadline = Instant::now() + Duration::from_secs(10);
        loop {
            let text = std::fs::read_to_string(&path).unwrap_or_default();
            if let Ok(pid) = text.trim().parse() {
                return pid;
            }
            assert!(Instant::now() < deadline, "no pid in agent.pid: {text:?}");
            std::thread::sleep(Duration::from_millis(10));
        }
    }

    /// Waits for `sub-next` to end; true if it reported success.
    #[track_caller]
    pub fn ended(&mut self) -> bool {
        let start = Instant::now();
        loop {
            if let Some(status) = self.child.try_wait().expect("wait") {
                return status.success();
            }
            assert!(start.elapsed() < TIMEOUT, "still runs:\n{}", self.text());
            std::thread::sleep(Duration::from_millis(10));
        }
    }

    /// Everything the interface changed about the terminal is undone.
    #[track_caller]
    pub fn assert_restored(&self) {
        assert_eq!(settings(&*self.master), self.settings);
        self.until("the normal screen", |screen| {
            !screen.alternate_screen()
                && !screen.hide_cursor()
                && !screen.bracketed_paste()
                && screen.mouse_protocol_mode() == vt100::MouseProtocolMode::None
        });
    }
}

impl Drop for App {
    fn drop(&mut self) {
        // After a failed test; its hang-up ends the agent as well.
        if matches!(self.child.try_wait(), Ok(None)) {
            let _ = self.child.kill();
            let _ = self.child.wait();
        }
    }
}

fn settings(master: &dyn MasterPty) -> String {
    format!("{:?}", master.get_termios().expect("termios"))
}

const AGENT_PROGRAMS: [&str; 8] = [
    "claude",
    "claude-agent-acp",
    "codex",
    "agy",
    "opencode",
    "pi",
    "pi-acp",
    "omp",
];

/// The tests' PATH without agent programs. A folder that holds one, which may
/// be /usr/bin, is replaced by links to everything else in it.
pub fn path_without_agents() -> std::ffi::OsString {
    static PATH: OnceLock<std::ffi::OsString> = OnceLock::new();
    PATH.get_or_init(|| {
        let path = std::env::var_os("PATH").unwrap_or_default();
        let kept = std::env::split_paths(&path).map(|dir| {
            if AGENT_PROGRAMS.iter().any(|agent| dir.join(agent).exists()) {
                without_agents(&dir)
            } else {
                dir
            }
        });
        std::env::join_paths(kept).expect("PATH")
    })
    .clone()
}

/// Kept in the build folder and only ever added to, so that test runs can
/// share it.
fn without_agents(dir: &Path) -> PathBuf {
    let name = dir.to_string_lossy().replace('/', "+");
    let links = Path::new(env!("CARGO_TARGET_TMPDIR"))
        .join("without-agents")
        .join(name);
    std::fs::create_dir_all(&links).expect("links");
    for entry in std::fs::read_dir(dir).expect("PATH folder").flatten() {
        let name = entry.file_name();
        if AGENT_PROGRAMS.iter().any(|agent| name == *agent) {
            continue;
        }
        match std::os::unix::fs::symlink(entry.path(), links.join(name)) {
            Err(e) if e.kind() != std::io::ErrorKind::AlreadyExists => panic!("link: {e}"),
            _ => {}
        }
    }
    links
}

pub fn signal(name: &str, pid: u32) {
    let status = Command::new("kill")
        .args([&format!("-{name}"), &pid.to_string()])
        .status();
    assert!(status.expect("kill").success());
}

#[track_caller]
pub fn assert_ends(pid: u32) {
    let start = Instant::now();
    while Command::new("kill")
        .args(["-0", &pid.to_string()])
        .stderr(std::process::Stdio::null())
        .status()
        .expect("kill")
        .success()
    {
        assert!(start.elapsed() < TIMEOUT, "process {pid} still runs");
        std::thread::sleep(Duration::from_millis(20));
    }
}

/// The text of the row with the cursor.
pub fn cursor_row(screen: &vt100::Screen) -> String {
    let (row, _) = screen.cursor_position();
    let text = screen.contents_between(row, 0, row, u16::MAX);
    text.trim_end().to_string()
}

/// The screen without the blanks at the end of its rows.
pub fn rows(screen: &vt100::Screen) -> String {
    let text = screen.contents();
    let rows: Vec<_> = text.lines().map(str::trim_end).collect();
    rows.join("\n")
}

/// After a failed assertion somebody still has to read the terminal: on
/// macOS a process cannot end while its last output is unread, and the
/// failed test then waited for it forever.
#[test]
fn a_failed_assertion_does_not_leave_the_terminal_unread() {
    let mut app = App::mock(Value::Null);
    app.see("for shortcuts");
    let failed = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        app.with(|_| panic!("on purpose"));
    }));
    assert!(failed.is_err());
    app.keys("still read");
    app.until("what was typed afterwards", |s| {
        cursor_row(s) == "❯ still read"
    });
}

/// macOS hands out a frame in small pieces. A test that saw half of one
/// took a key hint that was about to go for an open composer.
#[test]
fn a_half_drawn_frame_is_never_seen() {
    let bytes = b"shell$ \x1b[?2026hone\x1b[Ktwo\x1b[?2026l\x1b[?2026hthree\x1b[?2026lend";
    for size in 1..=bytes.len() {
        let mut frames = Frames::default();
        let mut seen = Vec::new();
        for piece in bytes.chunks(size) {
            seen.extend(frames.whole(piece));
            let text = String::from_utf8(seen.clone()).expect("text");
            assert_eq!(
                text.matches(FRAME_BEGINS).count(),
                text.matches(FRAME_ENDS).count(),
                "in pieces of {size}: {text:?}"
            );
        }
        assert_eq!(seen, bytes, "in pieces of {size}");
    }
}
