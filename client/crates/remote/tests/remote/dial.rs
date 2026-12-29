//! What a person reads when the server cannot be reached.

use std::time::Duration;

use sub_remote::{Error, Network, Options, connect};
use sub_wire::Secret;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

use crate::relay::Relay;
use crate::server::{Server, Watch, pty};

async fn failure(
    config: &sub_wire::config::ClientConfig,
    options: Options,
) -> (Option<u16>, String) {
    match connect(config, options).await {
        Err(Error::Dial {
            status, message, ..
        }) => (status, message),
        Err(other) => panic!("{other:?}"),
        Ok(_) => panic!("connected"),
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn rejected_key_explains_how_to_fix() {
    let Some(server) = Server::start(&[pty("fakeagent", "")]) else {
        return;
    };
    let mut config = server.config();
    config.token = Secret::new("sub_k_wrong");
    let (status, message) = failure(&config, server.options("fakeagent")).await;
    assert_eq!(status, Some(401));
    assert!(
        message.contains("rejected the API key (HTTP 401)"),
        "{message}"
    );
    assert!(!message.contains("sub_k_wrong"), "{message}");

    let mut config = server.config();
    config.server += "/nothing-here";
    let (status, message) = failure(&config, server.options("fakeagent")).await;
    assert_eq!(status, Some(404));
    assert!(message.contains("has no sub2agent gateway"), "{message}");
}

#[tokio::test(flavor = "multi_thread")]
async fn untrusted_certificates_are_refused() {
    let Some(server) = Server::start(&[pty("fakeagent", "")]) else {
        return;
    };
    let (relay, ca) = Relay::start_tls(&server.address).await;
    let port = relay.address.split(':').nth(1).unwrap();
    let mut config = server.config();
    config.server = format!("wss://localhost:{port}");
    let (_, message) = failure(&config, server.options("fakeagent")).await;
    assert!(message.contains("cannot trust the server"), "{message}");
    // The right authority for another name.
    config.server = format!("wss://127.0.0.1:{port}");
    let mut options = server.options("fakeagent");
    options.network = Network::new(|_| None, vec![ca]);
    let (_, message) = failure(&config, options).await;
    assert!(message.contains("cannot trust the server"), "{message}");
}

#[tokio::test(flavor = "multi_thread")]
async fn dial_error_names_the_proxy() {
    let Some(server) = Server::start(&[pty("fakeagent", "")]) else {
        return;
    };
    let mut config = server.config();
    // Too long to exist, so no resolver is asked: some invent an answer.
    let host = "x".repeat(64) + ".invalid";
    config.keepalive = "20s".into(); // dials have 3 intervals; tests run side by side
    config.server = format!("wss://{host}");
    let (_, message) = failure(&config, server.options("fakeagent")).await;
    assert!(
        message.contains(&format!("(no such host {host})")),
        "{message}"
    );

    // Nobody listens there, and no other test gets the port. One bound and
    // not listening refuses on Linux, but never answers on macOS.
    let address = "127.0.0.1:1";
    let mut options = server.options("fakeagent");
    let proxy = format!("http://me:hunter2@{address}");
    let env = move |name: &str| (name == "HTTPS_PROXY").then(|| proxy.clone());
    options.network = Network::new(env, Vec::new());
    let (_, message) = failure(&config, options).await;
    let want = format!("(connection refused, through proxy http://{address})");
    assert!(message.contains(&want), "{message}");
    assert!(message.contains(&format!("NO_PROXY={host}")), "{message}");
    assert!(!message.contains("hunter2"), "{message}");
}

/// One connection through a proxy that speaks just enough of `kind`, and
/// what the client asked it for.
async fn proxy(kind: &'static str, target: String) -> (String, tokio::task::JoinHandle<String>) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("{kind}://me:p%40ss@{}", listener.local_addr().unwrap());
    let asked = tokio::spawn(async move {
        let (mut near, _) = listener.accept().await.unwrap();
        let mut asked = Vec::new();
        if kind == "http" {
            while !asked.ends_with(b"\r\n\r\n") {
                asked.push(near.read_u8().await.unwrap());
            }
            near.write_all(b"HTTP/1.1 200 OK\r\n\r\n").await.unwrap();
        } else {
            let methods = near.read_u16().await.unwrap() & 0xff;
            let mut skip = vec![0; methods.into()];
            near.read_exact(&mut skip).await.unwrap();
            near.write_all(&[5, 2]).await.unwrap();
            let mut login = vec![0; 1 + 1 + 2 + 1 + 4];
            near.read_exact(&mut login).await.unwrap();
            near.write_all(&[1, 0]).await.unwrap();
            let mut head = [0; 5];
            near.read_exact(&mut head).await.unwrap();
            assert_eq!(head[3], 3, "the proxy must look the name up");
            asked = vec![0; usize::from(head[4]) + 2];
            near.read_exact(&mut asked).await.unwrap();
            asked.extend(login);
            near.write_all(&[5, 0, 0, 1, 0, 0, 0, 0, 0, 0])
                .await
                .unwrap();
        }
        let mut far = tokio::net::TcpStream::connect(target).await.unwrap();
        tokio::spawn(async move { tokio::io::copy_bidirectional(&mut near, &mut far).await });
        String::from_utf8_lossy(&asked).into_owned()
    });
    (url, asked)
}

#[tokio::test(flavor = "multi_thread")]
async fn sessions_go_through_the_environments_proxy() {
    let Some(server) = Server::start(&[pty("fakeagent", "print('UP')")]) else {
        return;
    };
    for (kind, login) in [("http", "Basic bWU6cEBzcw=="), ("socks5", "p@ss")] {
        let (url, asked) = proxy(kind, server.address.clone()).await;
        let mut config = server.config();
        config.server = "ws://sub2agent.invalid".into();
        let mut options = server.options("fakeagent");
        let env = move |name: &str| (name == "http_proxy").then(|| url.clone());
        options.network = Network::new(env, Vec::new());
        let (_session, events) = connect(&config, options).await.unwrap();
        Watch::new(events).until_output("UP").await;
        let asked = asked.await.unwrap();
        assert!(asked.contains("sub2agent.invalid"), "{asked:?}");
        assert!(asked.contains(login), "{asked:?}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn a_server_that_never_answers_times_out() {
    let Some(server) = Server::start(&[pty("fakeagent", "")]) else {
        return;
    };
    let silent = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let mut config = server.config();
    config.server = format!("ws://{}", silent.local_addr().unwrap());
    let dialing = failure(&config, server.options("fakeagent"));
    let (_, message) = tokio::time::timeout(Duration::from_secs(5), dialing)
        .await
        .unwrap();
    assert!(message.contains("(timed out)"), "{message}");
}
