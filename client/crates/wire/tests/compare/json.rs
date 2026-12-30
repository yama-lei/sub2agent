use pretty_assertions::assert_eq;
use serde::Serialize;
use serde::de::DeserializeOwned;
use sub_wire::json::{self, JsonError};
use sub_wire::proto::*;

use crate::go::{self, Random};

/// Reads `data` as the type the helper calls `kind` and writes it again.
fn rewrite(kind: &str, data: &[u8]) -> Result<String, JsonError> {
    fn again<T: DeserializeOwned + Serialize>(data: &[u8]) -> Result<String, JsonError> {
        json::to_string(&json::from_slice::<T>(data)?)
    }
    match kind {
        "envelope" => again::<Envelope>(data),
        "hello" => again::<HelloPayload>(data),
        "welcome" => again::<WelcomePayload>(data),
        "sync_bundle" => again::<SyncBundlePayload>(data),
        "usage" => again::<UsagePayload>(data),
        "error" => again::<ErrorPayload>(data),
        "close" => again::<ClosePayload>(data),
        "pty_in" | "pty_out" => again::<PtyDataPayload>(data),
        "pty_resize" => again::<PtyResizePayload>(data),
        "acp_msg" => again::<AcpMsgPayload>(data),
        "mcp_tools_sync" => again::<McpToolsSyncPayload>(data),
        "mcp_call" => again::<McpCallPayload>(data),
        "mcp_result" => again::<McpResultPayload>(data),
        "mcp_cancel" => again::<McpCancelPayload>(data),
        "transcript_sync" => again::<TranscriptSyncPayload>(data),
        "transcript_upload" => again::<TranscriptUploadPayload>(data),
        "clip_req" => again::<ClipReqPayload>(data),
        "clip_resp" => again::<ClipRespPayload>(data),
        "file_stage" => again::<FileStagePayload>(data),
        "file_staged" => again::<FileStagedPayload>(data),
        "machine_hello" => again::<MachineHelloPayload>(data),
        "machine_ready" => again::<MachineReadyPayload>(data),
        "me" => again::<MeResponse>(data),
        "usage_response" => again::<UsageResponse>(data),
        "quota_response" => again::<QuotaResponse>(data),
        "quota_refresh" => again::<QuotaRefreshRequest>(data),
        "plan_request" => again::<TranscriptsPlanRequest>(data),
        "plan_response" => again::<TranscriptsPlanResponse>(data),
        "append_request" => again::<TranscriptsAppendRequest>(data),
        "append_response" => again::<TranscriptsAppendResponse>(data),
        _ => panic!("no type for {kind}"),
    }
}

/// For every type, JSON with every field set, and some with awkward values.
const FULL: &[(&str, &str)] = &[
    (
        "envelope",
        r#"{"v":1,"type":"hello","seq":18446744073709551615,"ack":2,"id":"req-1","payload":{"b":[1, 2.50,1E5],"a":"x y"}}"#,
    ),
    (
        "hello",
        r#"{"session_id":"s1","agent":"claude","model":"m[1m]","mode":"pty","tool_profile":"auto","cols":65535,"rows":40,"cwd":"/a <b> & c","os":"linux","shell":"bash","resume_id":"r1","steal":true,"last_server_seq":9,"env_meta":{"TZ":"UTC","A":"é\u2028"},"replaces":"s0","transcripts":{"key":"a2V5","project":"p","home":"/h","rewrite_tool_names":true,"files":[{"session_id":"s","subpath":"subagents/a.jsonl","size":10,"mtime":-5},{}]}}"#,
    ),
    (
        "welcome",
        r#"{"session_id":"s1","agent":"codex","mode":"acp","shadow_cwd":"/w","resumed":true,"gap":true,"last_client_seq":3,"ended":true,"cancelled":true,"offline_cancel_ms":120000,"capabilities":["a","b"],"transcripts":{"status":"on","need":[{"session_id":"s","subpath":"x.jsonl","offset":4,"prefix_sha256":"ab"}],"later":[{"session_id":"t","offset":0}],"gzip":true}}"#,
    ),
    (
        "sync_bundle",
        r##"{"instructions":[{"rel_path":"CLAUDE.md","content":"# hi\n\t\u0001\u007f"}],"skills":[{"dir":".claude/skills/a","skill_md":"x","files":["a.md"]}],"extra_files":[{"rel_path":"e","content":""}],"safe_settings":{"z":1,"model":"m","n":{"y":[true,null,1.5,1e21,1e-7,123456789012345678],"x":{}}},"git_status":" M a\n"}"##,
    ),
    (
        "usage",
        r#"{"input_tokens":1,"output_tokens":2,"cache_read":3,"cache_create":9223372036854775807,"cost_usd":0.000001234,"account_switched":true}"#,
    ),
    ("error", r#"{"code":"busy","message":"try <later>"}"#),
    ("close", r#"{"exit_code":0,"reason":"done"}"#),
    ("close", r#"{"reason":"editor closed"}"#),
    ("pty_in", r#"{"data_b64":"AAECAw=="}"#),
    ("pty_out", r#"{"data_b64":"+/8="}"#),
    ("pty_resize", r#"{"cols":120,"rows":40}"#),
    (
        "acp_msg",
        r#"{"jsonrpc_raw": {"jsonrpc" : "2.0", "id":1, "result":{"b":1,"a":"<\\\" >"}}}"#,
    ),
    (
        "mcp_tools_sync",
        r#"{"tools":[{"name":"Read","description":"d","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},{"name":"x"}]}"#,
    ),
    (
        "mcp_call",
        r#"{"call_id":"c","name":"Read","arguments":{"path":"a&b"}}"#,
    ),
    (
        "mcp_call",
        r#"{"call_id":"c","name":"Bash","arguments":{},"from":"Claude <Code>"}"#,
    ),
    (
        "machine_hello",
        r#"{"machine_id":"ab","name":"n","os":"linux","folder":"/a & b","level":"read","version":"1"}"#,
    ),
    ("machine_ready", r#"{"id":"m"}"#),
    (
        "mcp_result",
        r#"{"call_id":"c","content":[{"type":"text","text":"x"}],"is_error":true}"#,
    ),
    ("mcp_cancel", r#"{"call_id":"c"}"#),
    (
        "transcript_sync",
        r#"{"agent":"claude","session_id":"s","subpath":"a.jsonl","offset":7,"prefix_sha256":"00","lines":["{\"a\":1}",""]}"#,
    ),
    (
        "transcript_upload",
        r#"{"agent":"claude","session_id":"s","subpath":"a.jsonl","offset":7,"data_b64":"QQ==","encoding":"gzip","final":true,"sha256":"ff","skip":true}"#,
    ),
    ("clip_req", r#"{"mime_types":["image/png"],"req_id":"r"}"#),
    (
        "clip_resp",
        r#"{"data_b64":"QQ==","empty":false,"mime_type":"image/png","req_id":"r"}"#,
    ),
    (
        "file_stage",
        r#"{"data_b64":"QQ==","filename":"a.png","req_id":"r"}"#,
    ),
    ("file_staged", r#"{"remote_path":"/x","req_id":"r"}"#),
    (
        "me",
        r#"{"user":"u","email":"e@x","admin":true,"daily_budget_usd":10,"spent_today_usd":0.1,"day_start":5,"agents":[{"name":"claude","allowed":true,"ready":false}]}"#,
    ),
    (
        "usage_response",
        r#"{"since":1,"days":[{"date":"2026-12-01","turns":1,"input_tokens":2,"output_tokens":3,"cache_read":4,"cache_create":5,"cost_usd":1.25}],"models":[{"agent":"a","model":"m","turns":1,"input_tokens":2,"output_tokens":3,"cache_read":4,"cache_create":5,"cost_usd":100}]}"#,
    ),
    (
        "quota_response",
        r##"{"accounts":[{"agent":"claude","account":"#1","read_at":1,"tried_at":2,"error":"e","windows":[{"group":"g","name":"5h","used_percent":12.5,"resets_at":3}]}]}"##,
    ),
    ("quota_refresh", r#"{"agent":"claude","account":"a"}"#),
    (
        "plan_request",
        r#"{"key":"k","agent":"a","project":"p","files":[{"session_id":"s","size":1,"mtime":2}]}"#,
    ),
    (
        "plan_response",
        r#"{"status":"key_stale","need":[{"session_id":"s","offset":1}]}"#,
    ),
    (
        "append_request",
        r#"{"key":"k","agent":"a","project":"p","session_id":"s","subpath":"x","offset":1,"encoding":"gzip","data_b64":"QQ=="}"#,
    ),
    ("append_response", r#"{"offset":12}"#),
];

struct Pair {
    go: go::Go,
    good: usize,
    bad: usize,
}

impl Pair {
    fn start() -> Option<Self> {
        go::start().map(|go| Self {
            go,
            good: 0,
            bad: 0,
        })
    }

    /// Both must refuse `data`, or both read it and write the same bytes.
    fn check(&mut self, kind: &str, data: &[u8]) -> Option<String> {
        let shown = String::from_utf8_lossy(data);
        let go = self.go.run("json", kind, data);
        let rust = rewrite(kind, data);
        match (go, rust) {
            (Ok(go), Ok(rust)) => {
                // Go copies bytes that are not UTF-8 inside raw JSON; see
                // known_json_differences.
                assert_eq!(String::from_utf8_lossy(&go), rust, "{kind} {shown}");
                self.good += 1;
                Some(rust)
            }
            (Err(_), Err(_)) => {
                self.bad += 1;
                None
            }
            (go, rust) => panic!("{kind} {shown}\n  go: {go:?}\nrust: {rust:?}"),
        }
    }
}

#[test]
fn every_type_round_trips_both_ways() {
    let Some(mut pair) = Pair::start() else {
        return;
    };
    for (kind, text) in FULL {
        // Go reads what Rust wrote, and the reverse: the result is stable.
        let written = pair.check(kind, text.as_bytes()).expect(text);
        assert_eq!(
            pair.check(kind, written.as_bytes()).as_ref(),
            Some(&written)
        );
        for zero in ["{}", "null", " { } "] {
            pair.check(kind, zero.as_bytes()).expect(zero);
        }
    }
    // No frame type was forgotten above, and each opens as its payload.
    for kind in FrameType::KNOWN {
        if *kind == FrameType::Ack {
            // It says all in its envelope.
            let ack = Envelope::from_slice(br#"{"v":1,"type":"ack","seq":0,"ack":7}"#).unwrap();
            assert_eq!((&ack.kind, ack.ack), (kind, 7));
            assert!(ack.open().is_err());
            pair.check("envelope", ack.to_json().unwrap().as_bytes())
                .unwrap();
            continue;
        }
        let (_, text) = FULL
            .iter()
            .find(|(k, _)| *k == kind.as_str())
            .unwrap_or_else(|| panic!("no sample for {kind}"));
        let frame = format!(r#"{{"v":1,"type":"{kind}","seq":1,"payload":{text}}}"#);
        let envelope = Envelope::from_slice(frame.as_bytes()).unwrap();
        let payload = envelope.open().unwrap();
        assert_eq!(&payload.kind(), kind);
        let built = payload.to_envelope(1, 0, "").unwrap().to_json().unwrap();
        pair.check("envelope", built.as_bytes()).unwrap();
        assert_eq!(
            rewrite(kind.as_str(), text.as_bytes()).unwrap(),
            Envelope::from_slice(built.as_bytes())
                .unwrap()
                .payload
                .unwrap()
                .as_str()
        );
    }
}

/// Every field of every type with every kind of value, and the syntax errors.
#[test]
fn valid_and_invalid_values_get_the_same_verdict() {
    let Some(mut pair) = Pair::start() else {
        return;
    };
    let values = [
        "null",
        "true",
        "false",
        "0",
        "-0",
        "1",
        "-1",
        "1.0",
        "1e2",
        "0.1",
        "-0.0",
        "65535",
        "65536",
        "9223372036854775807",
        "9223372036854775808",
        "18446744073709551615",
        "18446744073709551616",
        "1e400",
        "1e-400",
        "5e-324",
        "123456789.125",
        "01",
        "+1",
        "1.",
        ".5",
        "-",
        "NaN",
        "\"\"",
        "\"x\"",
        "\"1\"",
        "[]",
        "{}",
        "[null]",
        "[1]",
        "[\"a\"]",
        "[{}]",
        "[[]]",
        "{\"a\":null}",
        "{\"a\":\"b\"}",
        "{\"a\":1}",
        "[1,]",
        "{\"a\":1,}",
        "{a:1}",
        "'x'",
        "\"\n\"",
        "\"\\x\"",
        "\"\\u12\"",
        "\"\\ud800\"",
        "\"\\ud83d\\ude00\"",
        "\"\\ud83d\\u0041\"",
        "\"\\udc00\\ud800x\"",
        "\"\\u0000\\u001f\\/\\b\\f\"",
        "\"\u{2028}<>&\u{7f}\"",
    ];
    for (kind, text) in FULL {
        let sample: serde_json::Value = serde_json::from_str(text).unwrap();
        for field in sample.as_object().unwrap().keys() {
            for value in values {
                pair.check(kind, format!(r#"{{"{field}":{value}}}"#).as_bytes());
            }
            let upper = field.to_uppercase();
            pair.check(
                kind,
                format!(r#"{{"{upper}":{}}}"#, sample[field]).as_bytes(),
            )
            .unwrap();
        }
        for text in values {
            pair.check(kind, text.as_bytes());
        }
    }
    for text in [
        "",
        " ",
        "{",
        "}",
        "{}{}",
        "{} x",
        "\u{feff}{}",
        "{\"v\":1} ",
        "// c\n{}",
        // The long s and the Kelvin sign fold onto ASCII letters.
        "{\"\u{17f}eq\":4}",
        "{\"AC\u{212a}\":4}",
        "{\"seq\":1,\"SEQ\":2}",
        "{\"SEQ\":2,\"seq\":1}",
        "{\"unknown\":{\"deep\":[1,2]},\"v\":3}",
        "{\"\\u0076\":7}",
    ] {
        pair.check("envelope", text.as_bytes());
    }
    for bytes in [
        &b"{\"id\":\"a\xffb\xc3\"}"[..],
        b"{\"id\":\"\xe2\x82\"}",
        b"{\"id\":\"\xed\xa0\x80\"}",
        b"\xff",
    ] {
        pair.check("envelope", bytes);
    }
    for depth in [100, 9_998, 9_999, 10_000, 10_001] {
        let text = format!("{{\"payload\":{}{}}}", "[".repeat(depth), "]".repeat(depth));
        pair.check("envelope", text.as_bytes());
    }
    assert!(
        pair.good > 500 && pair.bad > 500,
        "{} {}",
        pair.good,
        pair.bad
    );
}

#[test]
fn damaged_frames_get_the_same_verdict() {
    let Some(mut pair) = Pair::start() else {
        return;
    };
    let mut random = Random(1);
    let pieces: Vec<&[u8]> = vec![
        b"\"",
        b"{",
        b"}",
        b"[",
        b"]",
        b",",
        b":",
        b"\\",
        b"0",
        b"1",
        b"-",
        b".",
        b"e",
        b" ",
        b"\n",
        b"null",
        b"true",
        b"\\u00",
        b"\\ud83d",
        b"\xff",
        b"\xc3\xa9",
        b"<",
        b"s",
        b"K",
    ];
    for (kind, text) in FULL {
        for _ in 0..300 {
            let mut data = text.as_bytes().to_vec();
            for _ in 0..=random.below(2) {
                let at = random.below(data.len());
                let cut = (at + random.below(3)).min(data.len());
                let piece = pieces[random.below(pieces.len())];
                data.splice(at..cut, piece.iter().copied());
            }
            pair.check(kind, &data);
        }
    }
    assert!(
        pair.good > 500 && pair.bad > 500,
        "{} {}",
        pair.good,
        pair.bad
    );
}

#[test]
fn floats_are_written_the_same() {
    let Some(mut pair) = Pair::start() else {
        return;
    };
    let mut random = Random(2);
    for _ in 0..3000 {
        let digits = random.text(&["0", "1", "5", "9", "37", "."], 12);
        let text = format!(
            "1{}e{}",
            digits
                .replacen('.', "@", 1)
                .replace('.', "")
                .replace('@', "."),
            random.below(60) as i64 - 30
        );
        let text = text.replace(".e", "e");
        pair.check("usage", format!(r#"{{"cost_usd":{text}}}"#).as_bytes())
            .unwrap();
    }
}

/// Where Rust differs on purpose. Each is described in `json/mod.rs`.
#[test]
fn known_json_differences() {
    let Some(mut go) = go::start() else {
        return;
    };
    // A nil slice: the server counts both as no tools.
    let empty = "{}";
    assert_eq!(
        go.text("json_nil", "mcp_tools_sync", empty).unwrap(),
        r#"{"tools":null}"#
    );
    assert_eq!(
        rewrite("mcp_tools_sync", empty.as_bytes()).unwrap(),
        r#"{"tools":[]}"#
    );
    // The same object twice: Go merges, Rust takes the last.
    let twice = r#"{"transcripts":{"key":"k"},"transcripts":{"home":"h"}}"#;
    assert!(
        go.text("json", "hello", twice)
            .unwrap()
            .contains(r#""key":"k""#)
    );
    assert!(
        !rewrite("hello", twice.as_bytes())
            .unwrap()
            .contains(r#""key""#)
    );
    // Raw JSON that is not UTF-8: Go copies the byte, Rust writes U+FFFD.
    let bytes = b"{\"payload\":\"\xff\"}";
    let copied = go.run("json", "envelope", bytes).unwrap();
    assert!(copied.contains(&0xff));
    assert!(rewrite("envelope", bytes).unwrap().contains('\u{fffd}'));
    // Free-form values nested deeper than 128.
    let deep = format!(
        r#"{{"safe_settings":{{"a":{}{}}}}}"#,
        "[".repeat(200),
        "]".repeat(200)
    );
    assert!(go.text("json", "sync_bundle", &deep).is_ok());
    assert!(rewrite("sync_bundle", deep.as_bytes()).is_err());
}
