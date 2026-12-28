//! The HTTP server inside `opencode acp`, over loopback.

use std::io::{BufRead, BufReader, Read, Write};
use std::net::{Ipv4Addr, SocketAddr, TcpListener, TcpStream};
use std::process::Command;
use std::time::Duration;

use base64::Engine as _;
use serde_json::Value;

use super::Request;
use crate::bridge::text;

const CONNECT: Duration = Duration::from_secs(5);
/// `/share` waits for opencode's own service.
const ANSWER: Duration = Duration::from_secs(60);
/// A whole conversation with what its tools printed must fit.
const MAX_ANSWER: u64 = 256 << 20;
const MAX_EVENT: usize = 32 << 20;

/// Where one opencode process listens. No `Debug`: it holds the password.
pub struct Server {
    address: SocketAddr,
    password: String,
}

impl Server {
    /// Picks a free port and a password. Without one, opencode lets every
    /// local user run commands through its server.
    pub fn new() -> Result<Self, String> {
        let address = TcpListener::bind((Ipv4Addr::LOCALHOST, 0))
            .and_then(|listener| listener.local_addr())
            .map_err(|e| format!("no free port for opencode: {e}"))?;
        let mut bytes = [0u8; 24];
        getrandom::fill(&mut bytes).map_err(|e| format!("no password for opencode: {e}"))?;
        let password = bytes.iter().map(|b| format!("{b:02x}")).collect();
        Ok(Self { address, password })
    }

    /// Makes `opencode acp` listen here and nowhere else.
    pub fn configure(&self, cmd: &mut Command) {
        cmd.args(["--hostname", "127.0.0.1", "--mdns=false", "--port"])
            .arg(self.address.port().to_string())
            .env("OPENCODE_SERVER_USERNAME", "opencode")
            .env("OPENCODE_SERVER_PASSWORD", &self.password);
    }

    /// HTTP/1.0, so that the body ends with the connection.
    fn send(&self, method: &str, path: &str, body: &[u8]) -> std::io::Result<TcpStream> {
        let mut stream = TcpStream::connect_timeout(&self.address, CONNECT)?;
        stream.set_read_timeout(Some(ANSWER))?;
        stream.set_write_timeout(Some(ANSWER))?;
        let login = format!("opencode:{}", self.password);
        let login = base64::engine::general_purpose::STANDARD.encode(login);
        let head = format!(
            "{method} {path} HTTP/1.0\r\nHost: {}\r\nAuthorization: Basic {login}\r\n\
             Content-Type: application/json\r\nContent-Length: {}\r\n\r\n",
            self.address,
            body.len()
        );
        stream.write_all(head.as_bytes())?;
        stream.write_all(body)?;
        Ok(stream)
    }

    /// Sends one request and reads its answer.
    pub fn request(&self, request: &Request) -> Result<Value, String> {
        let body = request
            .body
            .as_ref()
            .map(Value::to_string)
            .unwrap_or_default();
        let answer = self
            .send(request.method, &request.path, body.as_bytes())
            .and_then(|stream| {
                let mut reader = BufReader::new(stream);
                let status = head(&mut reader)?;
                let mut body = Vec::new();
                reader.take(MAX_ANSWER).read_to_end(&mut body)?;
                Ok((status, body))
            });
        let (status, body) = answer.map_err(|e| format!("its server does not answer: {e}"))?;
        let value: Option<Value> = serde_json::from_slice(&body).ok();
        if (200..300).contains(&status) {
            return value.ok_or_else(|| "its server gave an unreadable answer".into());
        }
        let value = value.unwrap_or_default();
        let why = ["/data/message", "/message", "/name", "/_tag"]
            .iter()
            .map(|at| text(&value, at))
            .find(|why| !why.is_empty());
        Err(match why {
            Some(why) => why.into(),
            None => format!("its server answered with status {status}"),
        })
    }

    /// Reads events until the connection ends.
    pub fn follow(&self, mut each: impl FnMut(Value)) -> std::io::Result<()> {
        let mut reader = BufReader::new(self.send("GET", "/global/event", b"")?);
        if head(&mut reader)? != 200 {
            return Err(std::io::ErrorKind::PermissionDenied.into());
        }
        while let Some(line) = crate::jsonrpc::read_line(&mut reader, MAX_EVENT)? {
            let data = line.strip_prefix(b"data:");
            if let Some(event) = data.and_then(|data| serde_json::from_slice(data).ok()) {
                each(event);
            }
        }
        Ok(())
    }
}

/// Reads an answer up to its body and returns the status.
fn head(reader: &mut impl BufRead) -> std::io::Result<u16> {
    let mut status = None;
    // A head is short; whatever does not end is none.
    for _ in 0..100 {
        let mut line = String::new();
        reader.by_ref().take(16 << 10).read_line(&mut line)?;
        let line = line.trim_end();
        if status.is_none() {
            status = line.split(' ').nth(1).and_then(|code| code.parse().ok());
        }
        if line.is_empty() {
            break;
        }
    }
    status.ok_or_else(|| std::io::ErrorKind::InvalidData.into())
}
