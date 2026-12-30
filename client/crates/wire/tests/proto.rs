//! The tests of the Go package `internal/proto`.

use sub_wire::Base64;
use sub_wire::proto::*;

#[test]
fn envelope_round_trip() {
    let hello = HelloPayload {
        agent: "claude".into(),
        mode: Mode::Pty,
        cols: 120,
        rows: 40,
        cwd: "/workspace/app".into(),
        os: "linux".into(),
        shell: "bash".into(),
        ..HelloPayload::default()
    };
    let raw = Payload::Hello(hello.clone())
        .to_envelope(1, 0, "req-1")
        .unwrap()
        .to_json()
        .unwrap();
    let got = Envelope::from_slice(raw.as_bytes()).unwrap();
    assert_eq!((got.v, got.seq, got.id.as_str()), (VERSION, 1, "req-1"));
    assert_eq!(got.kind, FrameType::Hello);
    assert_eq!(got.open().unwrap(), Payload::Hello(hello));
}

#[test]
fn a_frame_of_an_unknown_type_is_refused_not_skipped() {
    let frame = Envelope::from_slice(br#"{"v":1,"type":"sudo","seq":1,"payload":{}}"#).unwrap();
    assert_eq!(frame.kind, FrameType::Other("sudo".into()));
    let error = frame.open().unwrap_err().to_string();
    assert!(error.contains("sudo"), "{error}");
}

#[test]
fn valid_session_id_rejects_flags_and_traversal() {
    for s in [
        "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a",
        "019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b",
        "a1b2c3d4e5f6a1b2c3d4e5f6",
        "ses_1234.v2",
        "rollout-2026-12-08T10-00-00-019a2b3c",
    ] {
        assert!(valid_session_id(s).is_ok(), "{s:?}");
    }
    let long = "a".repeat(129);
    for s in [
        "",
        "--dangerously-bypass-approvals-and-sandbox",
        "-c",
        "../../.bashrc",
        "a..b",
        ".hidden",
        "a/b",
        r"a\b",
        "a b",
        "a\0b",
        "a\nb",
        &long,
    ] {
        assert!(valid_session_id(s).is_err(), "{s:?} accepted");
    }
}

#[test]
fn valid_model_rejects_flags() {
    for s in [
        "claude-opus-4-6[1m]",
        "sonnet",
        "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
        "gpt-5.1-codex",
        "openai/gpt-5",
        "claude-3-5-sonnet@20240620",
        "gemini-2.5-pro",
    ] {
        assert!(valid_model(s).is_ok(), "{s:?}");
    }
    let long = "m".repeat(201);
    for s in [
        "",
        "--model",
        "-m",
        "a b",
        "x;rm -rf /",
        "../x",
        "a\nb",
        &long,
    ] {
        assert!(valid_model(s).is_err(), "{s:?} accepted");
    }
}

#[test]
fn valid_agent_names() {
    for s in [
        "claude",
        "codex",
        "pi",
        "agy",
        "opencode",
        "my-agent",
        "fakeagent",
        "a1_b",
    ] {
        assert!(valid_agent_name(s).is_ok(), "{s:?}");
    }
    let long = "a".repeat(33);
    for s in ["", "Claude", "../x", "1x", "-x", "a/b", "a.b", &long] {
        assert!(valid_agent_name(s).is_err(), "{s:?} accepted");
    }
}

#[test]
fn valid_subpaths() {
    for s in [
        "subagents/agent-a1b2c3.jsonl",
        "subagents/agent-a1b2c3.meta.json",
        "x.jsonl",
        "a/b/c/d.jsonl",
    ] {
        assert!(valid_subpath(s).is_ok(), "{s:?}");
    }
    let long = format!("{}x.jsonl", "a/".repeat(300));
    for s in [
        "",
        "../x.jsonl",
        "a/../../x.jsonl",
        "/etc/passwd.json",
        r"a\b.jsonl",
        "a//b.jsonl",
        "./a.jsonl",
        "a/./b.jsonl",
        "a/b/c/d/e.jsonl",
        "subagents/x.sh",
        "subagents/.x.jsonl",
        "subagents/",
        "a\0.jsonl",
        "a/b.jsonl/",
        &long,
    ] {
        assert!(valid_subpath(s).is_err(), "{s:?} accepted");
    }
}

#[test]
fn valid_client_paths() {
    for s in [
        "/home/a/proj",
        "/",
        r"C:\Users\a\proj",
        "c:/x",
        r"\\server\share\x",
    ] {
        assert!(valid_client_path(s).is_ok(), "{s:?}");
    }
    let long = format!("/{}", "a".repeat(5000));
    for s in ["", "rel/path", "/a\nb", "/a\x1bb", &long] {
        assert!(valid_client_path(s).is_err(), "{s:?} accepted");
    }
}

/// Debug output ends up in logs: what was said in the session
/// does not belong there.
#[test]
fn debug_output_shows_no_content() {
    let pty = Payload::PtyIn(PtyDataPayload {
        data_b64: Base64::encode("typed-password"),
    });
    for payload in [pty] {
        let frame = payload.to_envelope(1, 0, "").unwrap();
        for text in [format!("{payload:?}"), format!("{frame:?}")] {
            for secret in ["typed-password", Base64::encode("typed-password").as_str()] {
                assert!(!text.contains(secret), "{text}");
            }
        }
    }
}
