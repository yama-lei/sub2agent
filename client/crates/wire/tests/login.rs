//! The portal's login string, as `loginString` in internal/admin/index.html
//! writes it.
#![allow(clippy::unwrap_used)]

use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use sub_wire::Secret;
use sub_wire::login::{Login, PREFIX};

fn string(json: &str) -> String {
    format!("{PREFIX}{}", URL_SAFE_NO_PAD.encode(json))
}

#[test]
fn a_login_string_from_the_portal_holds_the_server_and_the_key() {
    let want = Login {
        server: "https://gw.example.com".into(),
        key: Secret::new("sub_k_abc"),
    };
    let text = string(r#"{"server":"https://gw.example.com","key":"sub_k_abc"}"#);
    assert_eq!(Login::parse(&text).unwrap(), want);
    assert_eq!(want.to_text().unwrap().expose(), text);
    // A terminal broke the line, a person copied the space around it.
    let (a, b) = text.split_at(30);
    assert_eq!(Login::parse(&format!(" {a}\r\n  {b} \n")).unwrap(), want);
}

#[test]
fn a_damaged_login_string_is_refused_and_never_quoted() {
    let good = string(r#"{"server":"https://gw.example.com","key":"sub_k_abc"}"#);
    for bad in [
        String::new(),
        "sub_k_abc".into(),
        PREFIX.into(),
        good[..good.len() - 5].into(),
        good.replace(PREFIX, "sublogin-"),
        string(r#"{"server":"https://gw.example.com"}"#),
        string(r#"{"server":"https://gw.example.com","key":""}"#),
        string(r#"{"server":"https://gw.example.com","key":"sub_k_abc\nx"}"#),
        string(r#"{"server":"","key":"sub_k_abc"}"#),
        string(r#"{"server":"https://sub_k_abc@gw.example.com","key":"sub_k_abc"}"#),
        string(r#"{"server":"ftp://gw.example.com","key":"sub_k_abc"}"#),
        string(r#"{"server":"https://gw.example.com","key":"sub_k_abc","new":1}"#),
    ] {
        let error = Login::parse(&bad).unwrap_err();
        let text = format!("{error} {error:?}");
        assert!(text.contains("not a login string"), "{text}");
        assert!(
            !text.contains("sub_k_abc") && !text.contains("gw."),
            "{text}"
        );
    }
    assert!(!format!("{:?}", Login::parse(&good).unwrap()).contains("sub_k_abc"));
}

/// It holds a key, so it must not be suggested, kept in history or shown.
#[test]
fn a_login_string_counts_as_private() {
    let text = string(r#"{"server":"https://gw.example.com","key":"sub_k_abc"}"#);
    assert!(sub_wire::privacy::likely_secret(&format!(
        "sub login <<< {text}"
    )));
}
