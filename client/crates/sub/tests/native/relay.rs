//! A loopback relay that ends TLS, as the proxy in front of a real server
//! does, and can freeze or refuse connections. Copied from the tests of
//! crate `remote`.

use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use rustls::pki_types::{PrivateKeyDer, PrivatePkcs8KeyDer};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt, split};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::watch;
use tokio_rustls::TlsAcceptor;

#[derive(Clone, Copy, PartialEq)]
enum State {
    Open,
    /// The sockets stay open and nothing passes.
    Frozen,
    Cut,
}

pub struct Relay {
    pub address: String,
    pub connections: Arc<AtomicUsize>,
    state: watch::Sender<State>,
    refusing: Arc<Mutex<Option<Instant>>>,
}

impl Relay {
    pub async fn start(target: &str) -> Relay {
        Self::start_with(target, None).await
    }

    /// Ends TLS as `localhost`; returns the authority to trust, as PEM.
    pub async fn start_tls(target: &str) -> (Relay, String) {
        let ca_key = rcgen::KeyPair::generate().unwrap();
        let mut ca = rcgen::CertificateParams::new(Vec::new()).unwrap();
        ca.is_ca = rcgen::IsCa::Ca(rcgen::BasicConstraints::Unconstrained);
        let ca_cert = ca.self_signed(&ca_key).unwrap().pem();
        let issuer = rcgen::Issuer::new(ca, ca_key);
        let key = rcgen::KeyPair::generate().unwrap();
        let cert = rcgen::CertificateParams::new(vec!["localhost".into()])
            .unwrap()
            .signed_by(&key, &issuer)
            .unwrap();
        #[expect(deprecated)] // as in the client
        let provider = Arc::new(rustls::crypto::ring::default_provider());
        let key = PrivateKeyDer::from(PrivatePkcs8KeyDer::from(key.serialize_der()));
        let config = rustls::ServerConfig::builder_with_provider(provider)
            .with_safe_default_protocol_versions()
            .unwrap()
            .with_no_client_auth()
            .with_single_cert(vec![cert.der().clone()], key)
            .unwrap();
        let tls = TlsAcceptor::from(Arc::new(config));
        (Self::start_with(target, Some(tls)).await, ca_cert)
    }

    async fn start_with(target: &str, tls: Option<TlsAcceptor>) -> Relay {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap().to_string();
        let target = target.to_string();
        let (state, _) = watch::channel(State::Open);
        let connections = Arc::new(AtomicUsize::new(0));
        let (changes, count) = (state.clone(), connections.clone());
        let refusing = Arc::new(Mutex::new(None));
        let refuse = refusing.clone();
        tokio::spawn(async move {
            loop {
                let (near, _) = listener.accept().await.unwrap();
                count.fetch_add(1, Ordering::SeqCst);
                if refuse
                    .lock()
                    .unwrap()
                    .is_some_and(|until| Instant::now() < until)
                {
                    continue;
                }
                let Ok(far) = TcpStream::connect(&target).await else {
                    continue; // the server restarts
                };
                let (tls, state) = (tls.clone(), changes.subscribe());
                tokio::spawn(async move {
                    match tls {
                        None => relay(near, far, state).await,
                        Some(tls) => {
                            if let Ok(near) = tls.accept(near).await {
                                relay(near, far, state).await;
                            }
                        }
                    }
                });
            }
        });
        Relay {
            address,
            connections,
            state,
            refusing,
        }
    }

    /// Drops new connections for a while.
    pub fn refuse(&self, time: Duration) {
        *self.refusing.lock().unwrap() = Some(Instant::now() + time);
    }

    /// Turns every open connection into a black hole. New ones pass.
    pub fn freeze(&self) {
        self.state.send_replace(State::Frozen);
    }

    /// Drops every open connection. New ones pass.
    pub fn cut(&self) {
        self.state.send_replace(State::Cut);
    }
}

async fn relay(
    near: impl AsyncRead + AsyncWrite,
    far: TcpStream,
    mut state: watch::Receiver<State>,
) {
    let ((mut near_in, mut near_out), (mut far_in, mut far_out)) = (split(near), split(far));
    // Only a change after this connection began concerns it.
    state.mark_unchanged();
    let mut frozen = state.clone();
    tokio::select! {
        () = pump(&mut near_in, &mut far_out) => return,
        () = pump(&mut far_in, &mut near_out) => return,
        _ = state.changed() => {}
    }
    // The sockets live on until the end of this function.
    let _ = frozen.wait_for(|state| *state == State::Cut).await;
}

async fn pump(mut from: impl AsyncRead + Unpin, mut to: impl AsyncWrite + Unpin) {
    let mut buffer = vec![0; 32 << 10];
    loop {
        match from.read(&mut buffer).await {
            Ok(0) | Err(_) => return,
            Ok(n) => {
                if to.write_all(&buffer[..n]).await.is_err() || to.flush().await.is_err() {
                    return;
                }
            }
        }
    }
}
