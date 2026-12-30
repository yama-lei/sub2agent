//! `sub login` and `sub sync` against the real server.

use std::io;

use sub_api::{Api, ApiError};
use sub_remote::account::login;
use sub_remote::push::Pusher;
use sub_wire::Secret;
use sub_wire::config;
use sub_wire::login::Login;

use crate::server::{Server, pty};
use crate::transcripts::{SID_B, claude, machine, read, run, session_file, with_sync};

/// Go: TestSubSyncUploadsLocalHistory. `sub sync` uploads a project's local
/// history the sessions did not; a machine with nothing then resumes the
/// whole session, complete lines only.
#[tokio::test(flavor = "multi_thread")]
async fn sub_sync_uploads_local_history() {
    let script = claude("");
    let agents = [pty("claude", &script)];
    let Some(server) = Server::start_keepalive(&agents, "8m", "2s") else {
        return;
    };
    let config = with_sync(&server).await;
    let here = machine(&server, "home1");
    let cwd = here.cwd.display().to_string();
    let pad = "x".repeat(1000);
    let body = format!(
        "{{\"type\":\"user\",\"message\":{{\"role\":\"user\",\"content\":\"fix the parser\"}},\"cwd\":\"{cwd}\"}}\n{}",
        format!("{{\"type\":\"assistant\",\"pad\":\"{pad}\"}}\n").repeat(6000)
    ); // ~6 MB: two chunks
    let file = session_file(&here, SID_B);
    std::fs::create_dir_all(file.parent().unwrap()).unwrap();
    std::fs::write(&file, format!("{body}{{\"half\":")).unwrap();

    let mut pusher = Pusher::new(&config, &here.cwd).unwrap();
    pusher.home = here.home.clone();
    let plan = pusher.plan().await.unwrap();
    assert_eq!(plan.len(), 1, "{plan:?}");
    assert_eq!(plan[0].id, SID_B);
    assert_eq!(plan[0].title.as_deref(), Some("fix the parser"));
    assert_eq!(plan[0].bytes, body.len() as i64);
    let sent = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
    let told = sent.clone();
    pusher
        .push(&plan[0], move |n| told.lock().unwrap().push(n))
        .await
        .unwrap();
    let sent = sent.lock().unwrap().clone();
    assert!(sent.len() >= 2, "{sent:?}");
    assert_eq!(sent.last(), Some(&(body.len() as i64)));
    assert!(pusher.plan().await.unwrap().is_empty());

    let mut other = machine(&server, "home2");
    other.resume_id = SID_B.into();
    let resumed = session_file(&other, SID_B);
    run(&config, other).await;
    assert!(read(&resumed) == body, "the archive gave back another file");
}

/// A file that does not continue the archive's copy is skipped and named.
#[tokio::test(flavor = "multi_thread")]
async fn sub_sync_skips_a_diverged_file() {
    let Some(server) = Server::start(&[pty("claude", &claude(""))]) else {
        return;
    };
    let config = with_sync(&server).await;
    let here = machine(&server, "home1");
    let file = session_file(&here, SID_B);
    std::fs::create_dir_all(file.parent().unwrap()).unwrap();
    std::fs::write(&file, "{\"n\":1}\n").unwrap();
    let mut pusher = Pusher::new(&config, &here.cwd).unwrap();
    pusher.home = here.home.clone();
    let plan = pusher.plan().await.unwrap();
    pusher.push(&plan[0], |_| {}).await.unwrap();

    std::fs::write(&file, "{\"n\":\"other\"}\n{\"n\":2}\n").unwrap();
    let plan = pusher.plan().await.unwrap();
    let error = pusher.push(&plan[0], |_| {}).await.unwrap_err();
    assert_eq!(
        error,
        format!("local transcript does not continue the archive's copy: {SID_B}")
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn sync_needs_the_password_of_the_portal() {
    let Some(server) = Server::start(&[pty("claude", "pass")]) else {
        return;
    };
    let mut config = server.config();
    let api = Api::new(&config).unwrap();
    let error = api.sync_on(Secret::new("not it")).await.unwrap_err();
    assert!(matches!(error, ApiError::Refused(_)), "{error}");
    assert!(!api.me().await.unwrap().sync);
    let error = Pusher::new(&config, server.dir.path()).err().unwrap();
    assert_eq!(
        error,
        "cloud sync is off for this login: turn it on in /settings first"
    );
    config.token = Secret::new("sub_k_nope");
    let password = Secret::new(server.password.clone());
    let error = Api::new(&config)
        .unwrap()
        .sync_on(password)
        .await
        .unwrap_err();
    assert!(matches!(error, ApiError::KeyRefused), "{error}");
}

async fn sign_in(path: &std::path::Path, pasted: &str) -> (Result<(), String>, String) {
    let mut read = |_: &str| match pasted {
        "" => Err(io::Error::new(io::ErrorKind::UnexpectedEof, "EOF")),
        text => Ok(text.to_string()),
    };
    let mut out = Vec::new();
    let done = login(path, &mut out, &mut read).await;
    (done, String::from_utf8(out).unwrap())
}

fn login_string(server: &str, key: &str) -> String {
    let login = Login {
        server: server.into(),
        key: Secret::new(key),
    };
    login.to_text().unwrap().expose().into()
}

/// A login string that is damaged, cancelled or holds a key the server
/// refuses is never saved, and the config stays as it was.
#[tokio::test(flavor = "multi_thread")]
async fn a_refused_login_keeps_the_config() {
    let Some(server) = Server::start(&[pty("claude", "pass")]) else {
        return;
    };
    let path = server.path("config.toml");
    config::update_client(&path, |c| {
        c.server = server.url.clone();
        c.token = Secret::new("sub_k_old");
    })
    .unwrap();
    let before = std::fs::read(&path).unwrap();
    let wrong = login_string(&server.url, "sub_k_wrong_key_0123456789");
    for (pasted, want) in [
        (
            wrong.as_str(),
            "the key was not accepted, nothing was saved: the server refused",
        ),
        (&wrong[..wrong.len() - 3], "not a login string"),
        (&server.key, "not a login string"),
        ("  ", "sign-in cancelled: no login string entered"),
        ("", "sign-in cancelled: EOF"),
    ] {
        let (done, _) = sign_in(&path, pasted).await;
        let error = done.unwrap_err();
        assert!(error.starts_with(want), "{error}");
        assert!(!error.contains("sub_k_"), "{error}");
        assert_eq!(std::fs::read(&path).unwrap(), before);
    }
}

/// The login string is all a new machine needs: server, key and whether
/// this login syncs. Other settings stay.
#[tokio::test(flavor = "multi_thread")]
async fn a_login_string_signs_in_and_brings_the_sync_state() {
    let Some(server) = Server::start(&[pty("claude", "pass")]) else {
        return;
    };
    let path = server.path("config.toml");
    config::update_client(&path, |c| {
        c.server = "https://old.example.com".into();
        c.token = Secret::new("sub_k_old");
        c.transcript.sync = true;
        c.default_agent = "codex".into();
    })
    .unwrap();
    let text = login_string(&server.url, &server.key);
    let (done, said) = sign_in(&path, &text).await;
    done.unwrap();
    assert_eq!(
        said,
        format!(
            "Signed in to {} as tester. Saved to {}.\n\
             Cloud sync is off (turn it on in /settings).\n",
            server.url,
            path.display()
        )
    );
    let saved = config::read_client_file(&path).unwrap();
    assert_eq!(saved.server, server.url);
    assert_eq!(saved.token.expose(), server.key);
    assert_eq!(saved.default_agent, "codex");
    assert!(!saved.transcript.sync);
    assert_mode_0600(&path);

    with_sync(&server).await;
    let (done, said) = sign_in(&path, &text).await;
    done.unwrap();
    assert!(said.contains("Cloud sync is on"), "{said}");
    assert!(config::read_client_file(&path).unwrap().transcript.sync);
}

pub fn assert_mode_0600(path: &std::path::Path) {
    use std::os::unix::fs::PermissionsExt;
    let mode = std::fs::metadata(path).unwrap().permissions().mode();
    assert_eq!(mode & 0o777, 0o600, "{}", path.display());
}
