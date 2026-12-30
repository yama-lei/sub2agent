//! Transcripts kept by the server, with cloud sync on: what a session
//! mounts, uploads and writes back. The names are those of the Go tests
//! they follow (internal/server/transcripts_test.go, transcripts_lean_test.go).

use std::path::{Path, PathBuf};

use sub_remote::push::Pusher;
use sub_remote::{End, Event, Options, connect};
use sub_wire::Secret;
use sub_wire::config::ClientConfig;

use crate::server::{Server, Watch, pty};

pub const SID_A: &str = "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a";
pub const SID_B: &str = "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f";

/// Python: a fake claude with `sid` (its --resume argument), `cwd` (its
/// real folder) and `proj` (its session folder) set.
pub const FAKE_CLAUDE: &str = r#"
import os, re, sys
args = sys.argv[1:]
sid = args[args.index('--resume') + 1] if '--resume' in args else ''
cwd = os.path.realpath(os.getcwd())
config = os.environ['CLAUDE_CONFIG_' + 'D' + 'IR']  # the test replaces that word
proj = os.path.join(config, 'projects', re.sub('[^A-Za-z0-9]', '-', cwd))
os.makedirs(proj, exist_ok=True)
def add(name, line):
    with open(os.path.join(proj, name + '.jsonl'), 'a') as f:
        f.write(line + '\n')
"#;

pub fn claude(body: &str) -> String {
    format!("{FAKE_CLAUDE}{body}").replace("SID_A", SID_A)
}

/// The server's settings, cloud sync turned on with the user's password.
pub async fn with_sync(server: &Server) -> ClientConfig {
    let mut config = server.config();
    let password = Secret::new(server.password.clone());
    let api = sub_api::Api::new(&config).unwrap();
    api.sync_on(password).await.unwrap();
    config.transcript.sync = true;
    config
}

/// A machine of its own: its home folder, the project folder shared.
pub fn machine(server: &Server, name: &str) -> Options {
    let mut options = server.options("claude");
    let home = server.path(name);
    std::fs::create_dir_all(&home).unwrap();
    options.home = Some(home);
    options
}

pub fn session_file(options: &Options, sid: &str) -> PathBuf {
    let key = sub_gate::claude_project_key(&options.cwd);
    let home = options.home.as_deref().unwrap();
    home.join(".claude/projects")
        .join(key)
        .join(format!("{sid}.jsonl"))
}

pub fn read(path: &Path) -> String {
    std::fs::read_to_string(path).unwrap_or_default()
}

/// Runs a session to its end.
pub async fn run(config: &ClientConfig, options: Options) -> Watch {
    let (_session, events) = connect(config, options).await.unwrap();
    let mut watch = Watch::new(events);
    loop {
        match watch.event().await {
            Event::Ended(End::Exited { code: 0, .. }) => return watch,
            Event::Ended(end) => panic!("{end:?}: {}", watch.output),
            _ => {}
        }
    }
}

/// The point of the feature: a session written on one machine is placed, in
/// the sandbox's own paths, where claude resumes it natively in a later
/// session from another machine, which receives it in its own paths.
#[tokio::test(flavor = "multi_thread")]
async fn cloud_only_session_mounted_for_native_resume() {
    let script = claude(
        r#"
if not sid:
    add('SID_A', '{"n":1,"cwd":"%s"}' % cwd)
else:
    seen = open(os.path.join(proj, sid + '.jsonl')).read()
    ok = 'MOUNTED_IN_SANDBOX_FORM' if '"cwd":"%s"' % cwd in seen else 'NOT_MOUNTED'
    add(sid, '{"n":2,"mark":"%s","cwd":"%s"}' % (ok, cwd))
"#,
    );
    let Some(server) = Server::start(&[pty("claude", &script)]) else {
        return;
    };
    let config = with_sync(&server).await;

    let first = machine(&server, "home1");
    let local = first.cwd.display().to_string();
    let file1 = session_file(&first, SID_A);
    run(&config, first).await;
    let want1 = format!("{{\"n\":1,\"cwd\":\"{local}\"}}\n");
    assert_eq!(read(&file1), want1);

    let mut second = machine(&server, "home2");
    second.resume_id = SID_A.into();
    let file2 = session_file(&second, SID_A);
    run(&config, second).await;
    let want2 =
        format!("{want1}{{\"n\":2,\"mark\":\"MOUNTED_IN_SANDBOX_FORM\",\"cwd\":\"{local}\"}}\n");
    assert_eq!(read(&file2), want2);
}

/// A session the client has more of than the archive is uploaded from the
/// archive's end, archived, and mounted whole.
#[tokio::test(flavor = "multi_thread")]
async fn local_tail_uploaded_and_archived() {
    let script = claude(
        r#"
if sid:
    n = len(open(os.path.join(proj, sid + '.jsonl')).read().splitlines())
    add(sid, '{"n":"remote","lines_seen":%d}' % n)
"#,
    );
    let Some(server) = Server::start(&[pty("claude", &script)]) else {
        return;
    };
    let config = with_sync(&server).await;
    let mut here = machine(&server, "home1");
    let local = format!(
        "{{\"n\":1,\"cwd\":\"{}/a.go\"}}\n{{\"n\":2}}\n",
        here.cwd.display()
    );
    let file = session_file(&here, SID_A);
    std::fs::create_dir_all(file.parent().unwrap()).unwrap();
    std::fs::write(&file, &local).unwrap();
    here.resume_id = SID_A.into();
    run(&config, here).await;
    let added = "{\"n\":\"remote\",\"lines_seen\":2}\n";
    assert_eq!(read(&file), format!("{local}{added}"));

    // Another machine with nothing gets the whole session back.
    let other = machine(&server, "home2");
    let file2 = session_file(&other, SID_A);
    run(&config, other).await;
    assert_eq!(read(&file2), format!("{local}{added}"));
}

/// The first session with cloud sync on sent the project's whole local
/// history before the CLI started, and a slow link lost the session. A
/// local session the archive has never seen is uploaded only when it is
/// the one being resumed.
#[tokio::test(flavor = "multi_thread")]
async fn local_only_sessions_not_uploaded_at_start() {
    let Some(server) = Server::start(&[pty("claude", &claude(""))]) else {
        return;
    };
    let config = with_sync(&server).await;
    let here = machine(&server, "home1");
    for sid in [SID_A, SID_B] {
        let file = session_file(&here, sid);
        std::fs::create_dir_all(file.parent().unwrap()).unwrap();
        std::fs::write(
            &file,
            "{\"type\":\"user\",\"message\":{\"content\":\"hi\"}}\n",
        )
        .unwrap();
    }
    let home = here.home.clone().unwrap();
    let cwd = here.cwd.clone();
    run(&config, here).await;

    let mut pusher = Pusher::new(&config, &cwd).unwrap();
    pusher.home = Some(home);
    let mut left: Vec<String> = pusher
        .plan()
        .await
        .unwrap()
        .into_iter()
        .map(|s| s.id)
        .collect();
    left.sort();
    assert_eq!(left, [SID_A, SID_B]);
}

/// Resetting the password used to stop the sync of every machine. A login
/// that syncs opens the archive by itself; one whose sync was turned off
/// on the server is told so.
#[tokio::test(flavor = "multi_thread")]
async fn a_password_reset_keeps_sync_and_turning_it_off_is_told() {
    let script = claude("add('SID_A', '{}')");
    let Some(mut server) = Server::start(&[pty("claude", &script)]) else {
        return;
    };
    let config = with_sync(&server).await;
    let watch = run(&config, machine(&server, "home1")).await;
    assert!(watch.notices.is_empty(), "{:?}", watch.notices);

    server.reset_password();
    let again = machine(&server, "home2");
    let file = session_file(&again, SID_A);
    let watch = run(&config, again).await;
    assert!(watch.notices.is_empty(), "{:?}", watch.notices);
    assert!(read(&file).starts_with("{}\n"), "{:?}", read(&file));

    sub_api::Api::new(&config)
        .unwrap()
        .sync_off()
        .await
        .unwrap();
    let watch = run(&config, machine(&server, "home3")).await;
    let off = "cloud sync is off for this login on the server";
    assert!(
        watch.notices.iter().any(|n| n.contains(off)),
        "{:?}",
        watch.notices
    );
}
