//! Terminal sessions. The names are those of the Go tests they follow.

use std::sync::atomic::Ordering;
use std::time::Duration;

use sub_remote::{End, Event, NotSent, connect};
use sub_wire::Secret;

use crate::relay::Relay;
use crate::server::{Server, Watch, pty};

/// Python: `rpc(message)` talks to the server's own MCP shim.
const SHIM: &str = r#"
import json, os, subprocess, sys, time
cmd = json.loads(os.environ["SUB2AGENT_MCP_CMD_JSON"]); cmd[0] = SERVER_BIN
shim = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
def rpc(id, method, params={}):
    shim.stdin.write(json.dumps({"jsonrpc":"2.0","id":id,"method":method,"params":params}) + "\n")
    shim.stdin.flush()
    return json.loads(shim.stdout.readline())
def call(id, name, **arguments):
    return rpc(id, "tools/call", {"name":name,"arguments":arguments})["result"]["content"][0]["text"]
rpc(1, "initialize")
"#;

fn exited(event: &Event) -> i64 {
    match event {
        Event::Ended(End::Exited { code, .. }) => *code,
        other => panic!("{other:?}"),
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn end_to_end_wss_pty_and_reverse_mcp() {
    let script = format!(
        "{SHIM}
assert 'SYNC_MARKER' in open('CLAUDE.md').read()
print('FILE=' + call(2, 'Read', file_path='code.txt'))
print('SECRET=' + call(3, 'Read', file_path=DIR + '/home/.ssh/id_ed25519'))
print('SIZE=%dx%d' % os.get_terminal_size(), flush=True)
print('TYPED=' + sys.stdin.readline(), flush=True)
"
    );
    let Some(server) = Server::start(&[pty("fakeagent", &script)]) else {
        return;
    };
    let (relay, ca) = Relay::start_tls(&server.address).await;
    let mut config = server.config();
    config.server = format!(
        "https://localhost:{}",
        relay.address.split(':').nth(1).unwrap()
    );
    let mut options = server.options("fakeagent");
    options.network = sub_remote::Network::new(|_| None, vec![ca]);
    options.size = Some((91, 23));
    std::fs::write(options.cwd.join("CLAUDE.md"), "SYNC_MARKER").unwrap();
    std::fs::write(options.cwd.join("code.txt"), "ONLY_HERE").unwrap();

    std::fs::create_dir(server.path("home/.ssh")).unwrap();
    std::fs::write(server.path("home/.ssh/id_ed25519"), "PRIVATE_KEY").unwrap();

    let (session, events) = connect(&config, options).await.unwrap();
    let mut watch = Watch::new(events);
    watch.until_output("SIZE=").await;
    session.send_input(b"hello\r").await.unwrap();
    assert_eq!(exited(&watch.event().await), 0);
    for want in ["ONLY_HERE", "SECRET=", "SIZE=91x23", "TYPED=hello"] {
        assert!(watch.output.contains(want), "{want}: {}", watch.output);
    }
    assert!(!watch.output.contains("PRIVATE_KEY"), "{}", watch.output);
}

#[tokio::test(flavor = "multi_thread")]
async fn frozen_tunnel_reconnects_and_replays_output() {
    let script = "
import os, sys, time
print('BEFORE', flush=True)
while not os.path.exists(DIR + '/go-on'): time.sleep(0.02)
print('DURING-CUT', flush=True)
print('AFTER:' + sys.stdin.readline(), flush=True)
sys.exit(7)
";
    let Some(server) = Server::start(&[pty("fakeagent", script)]) else {
        return;
    };
    let relay = Relay::start(&server.address).await;
    let mut config = server.config();
    config.server = format!("ws://{}", relay.address);
    let (session, events) = connect(&config, server.options("fakeagent")).await.unwrap();
    let mut watch = Watch::new(events);
    watch.until_output("BEFORE").await;
    relay.freeze();
    std::fs::write(server.path("go-on"), "").unwrap();
    assert!(matches!(watch.event().await, Event::Lost));
    assert!(matches!(
        watch.event().await,
        Event::Reconnected { gap: false }
    ));
    watch.until_output("DURING-CUT").await;
    session.send_input(b"typed-after\r").await.unwrap();
    assert_eq!(exited(&watch.event().await), 7);
    assert!(
        watch.output.contains("AFTER:typed-after"),
        "{}",
        watch.output
    );
    assert_eq!(watch.output.matches("DURING-CUT").count(), 1);
}

/// A tool that finishes while the connection is down: its result goes out
/// over the next one, and the tool does not run again.
#[tokio::test(flavor = "multi_thread")]
async fn tool_result_survives_a_lost_connection_and_the_tool_runs_once() {
    let script = format!(
        "{SHIM}
print('RESULT=' + call(2, 'Bash', command='echo ran >> runs; touch started; while [ ! -e finish ]; do sleep 0.02; done; echo the-answer'), flush=True)
sys.stdin.readline()
"
    );
    let Some(server) = Server::start(&[pty("fakeagent", &script)]) else {
        return;
    };
    let relay = Relay::start(&server.address).await;
    let mut config = server.config();
    config.server = format!("ws://{}", relay.address);
    let options = server.options("fakeagent");
    let cwd = options.cwd.clone();
    let (session, events) = connect(&config, options).await.unwrap();
    let mut watch = Watch::new(events);
    while !cwd.join("started").exists() {
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    relay.cut();
    assert!(matches!(watch.event().await, Event::Lost));
    std::fs::write(cwd.join("finish"), "").unwrap();
    assert!(matches!(watch.event().await, Event::Reconnected { .. }));
    watch.until_output("RESULT=the-answer").await;
    assert_eq!(std::fs::read_to_string(cwd.join("runs")).unwrap(), "ran\n");
    assert_eq!(watch.notices, [] as [&str; 0]);
    session.close("done").await;
    assert!(matches!(watch.event().await, Event::Ended(_)));
}

/// A reply written into a dead tunnel may or may not have arrived. It is
/// not sent again, and the user hears of it.
#[tokio::test(flavor = "multi_thread")]
async fn unknown_tool_result_is_reported_and_not_resent() {
    let script = format!(
        "{SHIM}
print('RESULT=' + call(2, 'Bash', command='touch started; while [ ! -e finish ]; do sleep 0.01; done; echo the-answer'), flush=True)
"
    );
    let Some(server) = Server::start(&[pty("fakeagent", &script)]) else {
        return;
    };
    let relay = Relay::start(&server.address).await;
    let mut config = server.config();
    config.server = format!("ws://{}", relay.address);
    config.keepalive = "500ms".into();
    let options = server.options("fakeagent");
    let cwd = options.cwd.clone();
    let (session, events) = connect(&config, options).await.unwrap();
    let mut watch = Watch::new(events);
    while !cwd.join("started").exists() {
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    relay.freeze();
    std::fs::write(cwd.join("finish"), "").unwrap();
    assert!(matches!(watch.event().await, Event::Lost));
    assert!(matches!(watch.event().await, Event::Reconnected { .. }));
    tokio::time::sleep(Duration::from_millis(500)).await;
    session.close("done").await;
    assert!(matches!(watch.event().await, Event::Ended(_)));
    assert!(
        watch.notices[0].contains("1 tool result;"),
        "{:?}",
        watch.notices
    );
    assert!(!watch.output.contains("RESULT="), "{}", watch.output);
}

#[tokio::test(flavor = "multi_thread")]
async fn giving_up_after_a_dropped_connection_does_not_panic() {
    let Some(mut server) = Server::start(&[pty("fakeagent", "input()")]) else {
        return;
    };
    let (session, events) = connect(&server.config(), server.options("fakeagent"))
        .await
        .unwrap();
    let mut watch = Watch::new(events);
    session.give_up(); // connected: means nothing
    server.stop();
    assert!(matches!(watch.event().await, Event::Lost));
    assert_eq!(session.send_input(b"x").await, Err(NotSent));
    session.give_up();
    let Event::Ended(End::Lost(why)) = watch.event().await else {
        panic!()
    };
    assert!(why.contains("gave up reconnecting"), "{why}");
}

#[tokio::test(flavor = "multi_thread")]
async fn a_session_gone_while_disconnected_says_so() {
    let script = "print('UP', flush=True); input()";
    let Some(server) = Server::start_with(&[pty("fakeagent", script)], "300ms") else {
        return;
    };
    let relay = Relay::start(&server.address).await;
    let mut config = server.config();
    config.server = format!("ws://{}", relay.address);
    config.keepalive = "8s".into(); // the first try comes after 500 ms
    let (_session, events) = connect(&config, server.options("fakeagent")).await.unwrap();
    let mut watch = Watch::new(events);
    watch.until_output("UP").await;
    relay.refuse(Duration::from_millis(1500));
    relay.cut();
    assert!(matches!(watch.event().await, Event::Lost));
    let Event::Ended(End::Lost(why)) = watch.event().await else {
        panic!()
    };
    assert!(
        why.starts_with("session ended while disconnected (gone)"),
        "{why}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn resize_staging_and_clipboard_reach_the_agent() {
    let script = "
import os, signal, sys, time
signal.signal(signal.SIGWINCH, lambda *_: print('SIZE=%dx%d' % os.get_terminal_size(), flush=True))
print('UP', flush=True)
print('STAGED=' + open(sys.stdin.readline().strip()).read(), flush=True)
";
    let Some(server) = Server::start(&[pty("fakeagent", script)]) else {
        return;
    };
    let (session, events) = connect(&server.config(), server.options("fakeagent"))
        .await
        .unwrap();
    let mut watch = Watch::new(events);
    watch.until_output("UP").await;
    session.resize(77, 33).await;
    watch.until_output("SIZE=77x33").await;
    let path = session.stage_file("notes.txt", b"from-here").await.unwrap();
    session
        .send_input(format!("{path}\r").as_bytes())
        .await
        .unwrap();
    watch.until_output("STAGED=from-here").await;
}

/// Go: TestAttachmentTooLargeForAFrameIsNotStaged. Base64 made the frame
/// larger than the 32 MiB the server reads, and it dropped the connection.
#[tokio::test(flavor = "multi_thread")]
async fn attachment_too_large_for_a_frame_is_not_staged() {
    let script = "
import sys
print('UP', flush=True)
print('STAGED=' + open(sys.stdin.readline().strip()).read(), flush=True)
";
    let Some(server) = Server::start(&[pty("fakeagent", script)]) else {
        return;
    };
    let (session, events) = connect(&server.config(), server.options("fakeagent"))
        .await
        .unwrap();
    let mut watch = Watch::new(events);
    watch.until_output("UP").await;
    let big = vec![0; 49 << 19]; // 24.5 MiB
    let refused = session.stage_file("big.png", &big).await.unwrap_err();
    assert!(refused.contains("over 20 MB"), "{refused}");
    // The connection is the same one: nothing was lost.
    let path = session.stage_file("notes.txt", b"after").await.unwrap();
    session
        .send_input(format!("{path}\r").as_bytes())
        .await
        .unwrap();
    watch.until_output("STAGED=after").await;
    assert!(
        !watch.notices.iter().any(|n| n.contains("reconnect")),
        "{:?}",
        watch.notices
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn close_ends_the_remote_agent() {
    let script = "
import os, time
open(DIR + '/pid', 'w').write(str(os.getpid()))
print('UP', flush=True)
time.sleep(60)
";
    let Some(server) = Server::start(&[pty("fakeagent", script)]) else {
        return;
    };
    let (session, events) = connect(&server.config(), server.options("fakeagent"))
        .await
        .unwrap();
    let mut watch = Watch::new(events);
    watch.until_output("UP").await;
    session.close("bye").await;
    assert!(matches!(watch.event().await, Event::Ended(_)));
    let pid = std::fs::read_to_string(server.path("pid")).unwrap();
    let process = std::path::PathBuf::from("/proc").join(pid);
    for _ in 0..100 {
        if !process.exists() {
            return;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    panic!("the agent still runs");
}

#[tokio::test(flavor = "multi_thread")]
async fn a_server_error_before_the_welcome_is_told() {
    let Some(server) = Server::start(&[pty("fakeagent", "")]) else {
        return;
    };
    let error = connect(&server.config(), server.options("other")).await;
    let error = error.err().unwrap().to_string();
    assert!(error.starts_with("server rejected session ("), "{error}");
}

#[tokio::test(flavor = "multi_thread")]
async fn empty_config_explains_setup_instead_of_dialing() {
    let Some(server) = Server::start(&[pty("fakeagent", "")]) else {
        return;
    };
    let relay = Relay::start(&server.address).await;
    let mut config = server.config();
    config.server = format!("ws://{}", relay.address);
    config.token = Secret::new(" ");
    let error = connect(&config, server.options("fakeagent")).await;
    let error = error.err().unwrap().to_string();
    for want in ["not set up yet", "client.toml", "sub init --server"] {
        assert!(error.contains(want), "{error}");
    }
    assert_eq!(relay.connections.load(Ordering::SeqCst), 0);
}

/// Go: ReadLocalClipboard counts too much content as none, for the same
/// 32 MiB frame limit.
#[tokio::test(flavor = "multi_thread")]
async fn clipboard_too_large_for_a_frame_is_answered_empty() {
    let script = "
import subprocess, sys
for size in ['big', 'small']:
    r = subprocess.run([SERVER_BIN, '_xclip-shim', '-o', '-t', 'image/png'], capture_output=True)
    print('CLIP=%s:%d:%s' % (size, len(r.stdout), r.stderr.decode().strip()), flush=True)
";
    let Some(server) = Server::start(&[pty("fakeagent", script)]) else {
        return;
    };
    let (session, events) = connect(&server.config(), server.options("fakeagent"))
        .await
        .unwrap();
    let mut watch = Watch::new(events);
    for size in [21 << 20, 5] {
        let Event::Clipboard { req_id, .. } = watch.event().await else {
            panic!("no clipboard request: {}", watch.output);
        };
        session
            .answer_clipboard(&req_id, "image/png", &vec![7; size])
            .await;
    }
    watch.until_output("CLIP=small:5:").await;
    assert!(
        watch.output.contains("CLIP=big:0:clipboard empty"),
        "{}",
        watch.output
    );
}

/// With every account in use, the server refused a session at once. The
/// queue outlasts the client's ordinary wait for an answer.
#[tokio::test(flavor = "multi_thread")]
async fn a_session_waits_in_the_queue_for_a_free_account() {
    let script = "import time\nprint('UP', flush=True)\ntime.sleep(60)\n";
    let Some(server) = Server::start(&[pty("fakeagent", script)]) else {
        return;
    };
    let mut open = Vec::new();
    // As many as the account takes.
    for _ in 0..4 {
        let opened = connect(&server.config(), server.options("fakeagent")).await;
        let (session, events) = opened.unwrap();
        open.push((session, Watch::new(events)));
    }
    let (config, options) = (server.config(), server.options("fakeagent"));
    let waiting = tokio::spawn(async move { connect(&config, options).await });
    tokio::time::sleep(Duration::from_secs(2)).await;
    assert!(!waiting.is_finished(), "the account takes only four");

    let (first, _events) = open.remove(0);
    first.close("bye").await;
    let (_session, events) = waiting.await.unwrap().unwrap();
    Watch::new(events).until_output("UP").await;
}
