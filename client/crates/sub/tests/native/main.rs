//! `sub-next <agent>` in a real terminal against the real Go `sub2agentd`
//! over loopback WSS, with vendor CLIs played by Python scripts. Names
//! follow the Go tests they port.
#![cfg(unix)]
#![allow(clippy::unwrap_used, clippy::expect_used)]

#[allow(dead_code)] // copied whole
mod relay;
mod server;

use std::io::{Read, Write};
use std::num::NonZeroU16;
use std::path::Path;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use portable_pty::{Child, CommandBuilder, MasterPty, PtySize, native_pty_system};
use tokio::runtime::Runtime;

use relay::Relay;
use server::Server;

const TIMEOUT: Duration = Duration::from_secs(20);

/// The server and a TLS relay in front of it, so that `sub` dials WSS.
struct Rig {
    server: Server,
    relay: Relay,
    runtime: Runtime,
    /// The client's home; holds its config, the CA, the workspace.
    home: tempfile::TempDir,
}

impl Rig {
    fn start(agent: &str, script: &str) -> Option<Rig> {
        let server = Server::start(agent, script)?;
        let runtime = Runtime::new().unwrap();
        let (relay, ca) = runtime.block_on(Relay::start_tls(&server.address));
        let home = tempfile::tempdir().unwrap();
        std::fs::write(home.path().join("ca.pem"), ca).unwrap();
        std::fs::create_dir(home.path().join("work")).unwrap();
        let port = relay.address.rsplit(':').next().unwrap();
        let config = format!(
            "server = \"https://localhost:{port}\"\ntoken = {:?}\nkeepalive = \"100ms\"\n\
             [terminal]\npredict = \"always\"\n",
            server.key,
        );
        std::fs::write(home.path().join("config.toml"), config).unwrap();
        Some(Rig {
            server,
            relay,
            runtime,
            home,
        })
    }

    fn sub(&self, args: &[&str]) -> Sub {
        let home = self.home.path();
        let (config, work) = (home.join("config.toml"), home.join("work"));
        let mut all = args.to_vec();
        all.extend(["-config", config.to_str().unwrap()]);
        all.extend(["-cwd", work.to_str().unwrap()]);
        Sub::start(home, &all)
    }
}

/// `sub-next` in a terminal of its own.
struct Sub {
    master: Box<dyn MasterPty + Send>,
    input: Box<dyn Write + Send>,
    child: Box<dyn Child + Send + Sync>,
    screen: Arc<Mutex<(vt100::Parser, Vec<u8>)>>,
    settings: String,
}

impl Sub {
    fn start(home: &Path, args: &[&str]) -> Sub {
        let pty = native_pty_system()
            .openpty(PtySize {
                rows: 24,
                cols: 80,
                ..PtySize::default()
            })
            .unwrap();
        let mut command = CommandBuilder::new(env!("CARGO_BIN_EXE_sub-next"));
        command.args(args);
        // Never the settings, keys or proxies of whoever runs the tests.
        command.env_clear();
        command.env("PATH", std::env::var_os("PATH").unwrap_or_default());
        command.env("TERM", "xterm-256color");
        command.env("HOME", home);
        for name in ["XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"] {
            command.env(name, home.join(name));
        }
        command.env("SSL_CERT_FILE", home.join("ca.pem"));
        command.cwd(home);
        let settings = settings(&*pty.master);
        let mut reader = pty.master.try_clone_reader().unwrap();
        let screen = Arc::new(Mutex::new((
            vt100::Parser::new(
                NonZeroU16::new(24).unwrap(),
                NonZeroU16::new(80).unwrap(),
                0,
            ),
            Vec::new(),
        )));
        let shared = screen.clone();
        std::thread::spawn(move || {
            let mut bytes = [0; 4096];
            while let Ok(count @ 1..) = reader.read(&mut bytes) {
                let mut screen = shared.lock().unwrap();
                screen.0.process(&bytes[..count]);
                screen.1.extend_from_slice(&bytes[..count]);
            }
        });
        let child = pty.slave.spawn_command(command).unwrap();
        // Kept open, so that the terminal's settings can be read at the end.
        std::mem::forget(pty.slave);
        let input = pty.master.take_writer().unwrap();
        Sub {
            master: pty.master,
            input,
            child,
            screen,
            settings,
        }
    }

    /// All that was written, escapes included.
    fn output(&self) -> String {
        String::from_utf8_lossy(&self.screen.lock().unwrap().1).into_owned()
    }

    fn row(&self, row: u16) -> String {
        let screen = self.screen.lock().unwrap();
        screen
            .0
            .screen()
            .rows(0, 80)
            .nth(row.into())
            .unwrap_or_default()
    }

    fn contents(&self) -> String {
        self.screen.lock().unwrap().0.screen().contents()
    }

    /// Waits until `fits`; returns how long it took.
    #[track_caller]
    fn until(&self, what: &str, fits: impl Fn(&Sub) -> bool) -> Duration {
        let start = Instant::now();
        while !fits(self) {
            assert!(
                start.elapsed() < TIMEOUT,
                "never {what}: {:?}",
                self.output()
            );
            std::thread::sleep(Duration::from_millis(2));
        }
        start.elapsed()
    }

    #[track_caller]
    fn see(&self, text: &str) {
        self.until(&format!("saw {text:?}"), |sub| sub.output().contains(text));
    }

    fn send(&mut self, keys: &str) -> Instant {
        self.input.write_all(keys.as_bytes()).unwrap();
        self.input.flush().unwrap();
        Instant::now()
    }

    /// Waits for the end; the terminal must be as it was before.
    #[track_caller]
    fn exit_code(&mut self) -> u32 {
        let start = Instant::now();
        let status = loop {
            if let Some(status) = self.child.try_wait().unwrap() {
                break status;
            }
            assert!(start.elapsed() < TIMEOUT, "still runs: {:?}", self.output());
            std::thread::sleep(Duration::from_millis(10));
        };
        assert_eq!(settings(&*self.master), self.settings, "terminal settings");
        status.exit_code()
    }
}

impl Drop for Sub {
    fn drop(&mut self) {
        let _ = self.child.kill();
    }
}

fn settings(master: &dyn MasterPty) -> String {
    format!("{:?}", master.get_termios().unwrap())
}

/// A line editor in raw mode that echoes slowly, in capitals: what sub shows
/// before the echo is its own prediction, and the server's screen wins.
const EDITOR: &str = r#"
import os, re, signal, sys, time, tty
tty.setraw(0)
typed = ""
def w(text):
    os.write(1, text.encode())
def size(*_):
    c, r = os.get_terminal_size(0)
    w("\x1b7\x1b[24;1HSIZE %dx%d\x1b8" % (c, r))
signal.signal(signal.SIGWINCH, size)
w("\x1b[?1049h\x1b[?2004h\x1b[H> ")
size()
while True:
    data = os.read(0, 4096).decode()
    paste = re.search("\x1b\\[200~(.*)\x1b\\[201~", data)
    if paste:
        path = paste.group(1)
        w("\x1b[3;1HPASTED %s %s\x1b[1;%dH" % (path, open(path).read(), 3 + len(typed)))
        continue
    if data == "q":
        sys.exit(7)
    time.sleep(0.4)
    for key in data:
        if key == "\x7f":
            typed = typed[:-1]
            w("\b \b")
        else:
            typed += key.upper()
            w(key.upper())
"#;

/// The prediction window: the editor echoes after 400 ms.
const ECHO: Duration = Duration::from_millis(400);

/// Go: TestEndToEndWSSPTYAndReverseMCP and the predict_e2e tests, through
/// the binary: typing, prediction, resizing, image paste, exit code.
#[test]
fn end_to_end_wss_pty_typing_resize_paste_and_exit_code() {
    let Some(rig) = Rig::start("fakeagent", EDITOR) else {
        return;
    };
    let mut sub = rig.sub(&["fakeagent"]);
    sub.see("SIZE 80x24");

    // TestPredictE2ETypedCharsAppearBeforeEcho: the first key starts an
    // epoch that its echo confirms; after it keys are drawn at once.
    sub.send("1");
    sub.until("echoed 1", |s| s.row(0).starts_with("> 1"));
    std::thread::sleep(Duration::from_millis(100));
    let at = sub.send("ab");
    sub.until("predicted ab", |s| s.row(0).starts_with("> 1ab"));
    assert!(
        at.elapsed() < ECHO,
        "no faster than the echo: {:?}",
        at.elapsed()
    );
    // TestPredictE2EMispredictionEndsOnServerScreen: the capitals win.
    sub.until("echoed AB", |s| s.row(0).starts_with("> 1AB"));

    // The local size reaches the remote program.
    sub.master
        .resize(PtySize {
            rows: 30,
            cols: 100,
            ..PtySize::default()
        })
        .unwrap();
    sub.see("SIZE 100x30");

    // A dropped picture: the program gets a path on the server, and the
    // file is there.
    let picture = rig.home.path().join("work").join("my shot.png");
    std::fs::write(&picture, "PIXELS").unwrap();
    let quoted = format!("'{}'", picture.display());
    sub.send(&format!("\x1b[200~{quoted}\x1b[201~"));
    sub.see("PIXELS");
    let pasted = sub.contents();
    assert!(pasted.contains("PASTED /"), "{pasted}");
    let local = rig.home.path().to_str().unwrap();
    assert!(
        !pasted.contains(local),
        "the local path went through: {pasted}"
    );

    sub.send("q");
    assert_eq!(sub.exit_code(), 7);
    let output = sub.output();
    let reset = output
        .rfind("\x1b[?2004l")
        .expect("bracketed paste left on");
    assert!(
        output[reset..].contains("\x1b[?1049l"),
        "alternate screen left on"
    );
}

/// Go: TestFrozenTunnelReconnectsAndReplaysOutput.
#[test]
fn frozen_tunnel_reconnects_and_replays_output() {
    let script = "
import os, sys, time
print('BEFORE', flush=True)
while not os.path.exists(DIR + '/go-on'): time.sleep(0.02)
print('DURING-CUT', flush=True)
print('AFTER:' + sys.stdin.readline().strip(), flush=True)
sys.exit(7)
";
    let Some(rig) = Rig::start("fakeagent", script) else {
        return;
    };
    let mut sub = rig.sub(&["fakeagent"]);
    sub.see("BEFORE");
    rig.relay.freeze();
    std::fs::write(rig.server.path("go-on"), "").unwrap();
    sub.see("connection lost, reconnecting (Ctrl+C gives up)");
    sub.see("reconnected");
    sub.see("DURING-CUT");
    sub.send("typed-after-reconnect\r");
    assert_eq!(sub.exit_code(), 7);
    let output = sub.output();
    assert!(output.contains("AFTER:typed-after-reconnect"), "{output:?}");
    assert_eq!(output.matches("DURING-CUT").count(), 1, "{output:?}");
}

/// Go: TestGivingUpAfterADroppedConnectionDoesNotPanic. Ctrl+C while
/// reconnecting gives up, with Go's words, and exits 1.
#[test]
fn giving_up_after_a_dropped_connection_does_not_panic() {
    let script = "import time\nprint('UP', flush=True)\ntime.sleep(30)\n";
    let Some(rig) = Rig::start("fakeagent", script) else {
        return;
    };
    let mut sub = rig.sub(&["fakeagent"]);
    sub.see("UP");
    rig.relay.refuse(Duration::from_secs(60));
    rig.relay.freeze();
    sub.see("connection lost, reconnecting (Ctrl+C gives up)");
    sub.send("\x03");
    assert_eq!(sub.exit_code(), 1);
    sub.see("sub2agent: gave up reconnecting; the remote session ends on its own");
    assert!(!sub.output().contains("panicked"), "{:?}", sub.output());
    drop(rig.runtime);
}

/// Go: TestEmptyConfigExplainsSetupInsteadOfDialing and
/// TestFailedConnectLeavesTerminalAlone.
#[test]
fn empty_config_explains_setup_and_leaves_terminal_alone() {
    let home = tempfile::tempdir().unwrap();
    let config = home.path().join("config.toml");
    let mut sub = Sub::start(
        home.path(),
        &["claude", "-config", config.to_str().unwrap()],
    );
    assert_eq!(sub.exit_code(), 1);
    let output = sub.output();
    for want in [
        "sub-next: ",
        "not set up",
        config.to_str().unwrap(),
        "sub init --server",
    ] {
        assert!(output.contains(want), "{want}: {output:?}");
    }
    assert!(
        !output.contains('\x1b'),
        "the terminal was written to: {output:?}"
    );
}

/// Go: TestRejectedKeyExplainsHowToFix, against the real server.
#[test]
fn rejected_key_explains_how_to_fix() {
    let Some(rig) = Rig::start("fakeagent", "print('UP')") else {
        return;
    };
    let config = rig.home.path().join("config.toml");
    let text = std::fs::read_to_string(&config).unwrap();
    std::fs::write(&config, text.replace(&rig.server.key, "sub_k_revoked")).unwrap();
    let mut sub = rig.sub(&["pty", "fakeagent"]);
    assert_eq!(sub.exit_code(), 1);
    let output = sub.output();
    for want in ["API key", "sub init --token"] {
        assert!(output.contains(want), "{want}: {output:?}");
    }
    assert!(
        !output.contains('\x1b'),
        "the terminal was written to: {output:?}"
    );
}

/// Go's flag package exits 2 on a wrong flag.
#[test]
fn unknown_flag_is_a_usage_error() {
    let home = tempfile::tempdir().unwrap();
    let mut sub = Sub::start(home.path(), &["claude", "-yolo"]);
    assert_eq!(sub.exit_code(), 2);
    sub.see("flag provided but not defined: -yolo");
}
