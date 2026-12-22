//! The library API, against a Host on its socket and one in this process.

// clippy.toml allows these in test functions only, not in their helpers.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, Instant};

use common::*;
use serde_json::{Value, json};
use sub_host::Index;
use sub_host::client::{HostClient, Target};
use sub_host::host::{Host, Options};

fn reply_to_prompt(c: &mut HostClient) -> Value {
    let deadline = Instant::now() + Duration::from_secs(15);
    loop {
        assert!(Instant::now() < deadline, "no answer to the prompt");
        if let Some(v) = c.next(Duration::from_millis(100))
            && v.get("method").is_none()
        {
            return v["result"].clone();
        }
    }
}

fn text(c: &mut HostClient) -> String {
    let mut out = String::new();
    while let Some(v) = c.next(Duration::from_millis(200)) {
        out += v["params"]["update"]["content"]["text"]
            .as_str()
            .unwrap_or_default();
    }
    out
}

fn exercise(a: &Target, b: &Target, ws: &Path) {
    let mut one = HostClient::open(a, "").unwrap();
    let agents = one.agents(ws).unwrap();
    assert!(
        agents
            .iter()
            .any(|x| x["id"] == "local:mock" && x["availability"]["available"] == true)
    );
    let id = one.new_session(ws, Some("local:mock")).unwrap();
    one.prompt(&id, "hi").unwrap();
    assert_eq!(reply_to_prompt(&mut one)["stopReason"], "end_turn");

    let mut two = HostClient::open(b, "").unwrap();
    let listed = two.list(Some(ws)).unwrap();
    assert_eq!(listed[0]["sessionId"], json!(id));
    two.attach(&id, ws).unwrap();
    assert_eq!(two.status(&id).unwrap()["attachments"], 2);
    assert!(text(&mut two).contains("echo:hi"), "history");

    one.leave(&id).unwrap();
    assert_eq!(
        two.status(&id).unwrap()["runtime"],
        "live",
        "goes on for the other"
    );
    two.detach(&id).unwrap();
    let e = two.status("s_nope").unwrap_err();
    assert!(e.to_string().contains("unknown session"), "{e}");
}

#[test]
fn library_api_through_the_socket() {
    let f = Fixture::new();
    let _r = Running::start(&f.paths, sub_host::VERSION, f.mock_config(echo()), fast());
    let target = Target::Local {
        paths: f.paths.clone(),
        config: f.config.clone(),
        exe: None,
    };
    exercise(&target, &target, Path::new(&f.ws));
}

#[test]
fn library_api_in_process() {
    let f = Fixture::new();
    let cfg = f.mock_config(echo());
    let index = Index::open(&f.paths.index()).unwrap();
    let mut options = Options::new(sub_host::VERSION, Arc::new(move || Ok(cfg.clone())), index);
    options.sources = vec![Arc::new(hermetic())];
    let host = Host::new(options);
    let target = Target::Embedded(host.clone());
    exercise(&target, &target, Path::new(&f.ws));
    host.shutdown();
}

#[test]
fn library_api_reports_no_host_without_starting_one() {
    let f = Fixture::new();
    let target = Target::Local {
        paths: f.paths.clone(),
        config: f.config.clone(),
        exe: None,
    };
    let e = HostClient::open(&target, "").err().expect("no Host");
    assert!(e.to_string().contains("no Local Host is running"), "{e}");
}

#[test]
fn clients_in_the_same_process_do_not_share_a_detach_operation() {
    let f = Fixture::new();
    let _r = Running::start(&f.paths, sub_host::VERSION, f.mock_config(echo()), fast());
    let target = Target::Local {
        paths: f.paths.clone(),
        config: f.config.clone(),
        exe: None,
    };
    let mut owner = HostClient::open(&target, "").unwrap();
    let id = owner.new_session(Path::new(&f.ws), None).unwrap();
    for _ in 0..2 {
        let mut client = HostClient::open(&target, "").unwrap();
        client.attach(&id, Path::new(&f.ws)).unwrap();
        assert_eq!(owner.status(&id).unwrap()["attachments"], 2);
        client.detach(&id).unwrap();
        assert_eq!(owner.status(&id).unwrap()["attachments"], 1);
    }
}

/// A Host of another version refuses and closes at once. On macOS that made
/// the client fail with "Invalid argument" instead of naming the version, so
/// an upgrade never told the user to stop the old Host.
#[test]
fn refusal_from_a_closing_host_still_names_its_version() {
    use std::io::{BufRead, BufReader};
    use sub_host::ipc::{self, HelloReply, IpcError};

    const TRIES: usize = 20;
    let fx = Fixture::new();
    let listener = ipc::listen(&fx.paths).unwrap();
    let host = std::thread::spawn(move || {
        for _ in 0..TRIES {
            let socket = listener.accept().unwrap();
            let mut line = String::new();
            BufReader::new(&socket).read_line(&mut line).unwrap();
            let reply = HelloReply {
                proto: ipc::PROTOCOL_VERSION,
                version: "0.1.1".into(),
                error: "version mismatch".into(),
                ..HelloReply::default()
            };
            ipc::write_json(&socket, &reply).unwrap();
            let _ = socket.shutdown(std::net::Shutdown::Both);
        }
    });
    for _ in 0..TRIES {
        match ipc::connect(&fx.paths, "0.2.0", "local:mock", None) {
            Err(IpcError::Version { running, mine }) => {
                assert_eq!((running.as_str(), mine.as_str()), ("0.1.1", "0.2.0"));
            }
            Err(e) => panic!("wrong error: {e}"),
            Ok(_) => panic!("connected to a Host of another version"),
        }
    }
    host.join().unwrap();
}
