//! The client half of the tests of the Go package `internal/crypto`. Making
//! API keys and the server's master key file stay in Go.

use sub_wire::Secret;
use sub_wire::crypto::{KEY_SIZE, KeyBox, random_hex};

#[test]
fn box_opens_what_another_with_the_same_key_sealed() {
    let key = [9; KEY_SIZE];
    let plain = b"socks5://user:s3cr3t@1.2.3.4:1080";
    let sealed = KeyBox::new(&key).seal(plain).unwrap();
    assert!(!sealed.windows(6).any(|w| w == b"s3cr3t"));
    assert_eq!(KeyBox::new(&key).open(&sealed).unwrap(), plain);
    // Never the same nonce twice.
    assert_ne!(KeyBox::new(&key).seal(plain).unwrap(), sealed);
    assert!(KeyBox::new(&[8; KEY_SIZE]).open(&sealed).is_err());
}

#[test]
fn keys_stay_out_of_debug_output_and_errors() {
    let key = Secret::new("hunter2hunter2");
    let box_ = KeyBox::new(&[7; KEY_SIZE]);
    let error = box_.open(&[1; 64]).unwrap_err();
    let text = format!("{key:?} {error} {error:?} {box_:?}");
    assert!(!text.contains("hunter2") && !text.contains('7'), "{text}");
}

#[test]
fn random_hex_differs_each_time() {
    let a = random_hex::<16>().unwrap();
    assert_eq!(a.len(), 32);
    assert!(a.bytes().all(|b| b.is_ascii_hexdigit()));
    assert_ne!(a, random_hex::<16>().unwrap());
}
