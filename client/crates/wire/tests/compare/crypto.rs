use sub_wire::Base64;
use sub_wire::crypto::{KEY_SIZE, KeyBox};

use crate::go::{self, Answer, Go, Request};

const KEY: [u8; KEY_SIZE] = [7; KEY_SIZE];

fn ask(go: &mut Go, op: &str, data: &[u8], aad: &[u8]) -> Result<Vec<u8>, String> {
    go.ask(&Request {
        op,
        data: Base64::encode(data),
        key: Base64::encode(KEY),
        extra: Base64::encode(aad),
        ..Request::default()
    })
    .map(Answer::bytes)
}

#[test]
fn each_side_opens_what_the_other_sealed() {
    let Some(mut go) = go::start() else {
        return;
    };
    let rust = KeyBox::new(&KEY);
    let long = vec![0xa5; 1 << 20];
    for plain in [&b""[..], b"x", b"{\"a\":\"\xff\"}\n", &long] {
        assert_eq!(
            ask(&mut go, "open", &rust.seal(plain).unwrap(), b"").unwrap(),
            plain
        );
        let sealed = ask(&mut go, "seal", plain, b"").unwrap();
        assert_eq!(rust.open(&sealed).unwrap(), plain);
        let overhead = if plain.is_empty() { 0 } else { 28 };
        assert_eq!(sealed.len(), plain.len() + overhead);
        assert_eq!(rust.seal(plain).unwrap().len(), sealed.len());
        for aad in [&b""[..], b"sub2agent-transcript-dek:user"] {
            let sealed = rust.seal_with(plain, aad).unwrap();
            assert_eq!(ask(&mut go, "open_with", &sealed, aad).unwrap(), plain);
            let sealed = ask(&mut go, "seal_with", plain, aad).unwrap();
            assert_eq!(rust.open_with(&sealed, aad).unwrap(), plain);
        }
    }
}

#[test]
fn both_refuse_changed_data() {
    let Some(mut go) = go::start() else {
        return;
    };
    let rust = KeyBox::new(&KEY);
    let sealed = rust.seal_with(b"secret", b"aad").unwrap();
    let mut refused = |data: &[u8], aad: &[u8]| {
        assert!(rust.open_with(data, aad).is_err());
        assert!(ask(&mut go, "open_with", data, aad).is_err());
    };
    for at in 0..sealed.len() {
        let mut changed = sealed.clone();
        changed[at] ^= 1;
        refused(&changed, b"aad");
        refused(&sealed[..at], b"aad");
    }
    refused(&[&sealed[..], b"x"].concat(), b"aad");
    refused(&sealed, b"");
    refused(&sealed, b"other");
    for short in [&sealed[..1], &sealed[..12], &sealed[..27]] {
        assert!(rust.open(short).is_err());
        assert!(ask(&mut go, "open", short, b"").is_err());
    }
}
