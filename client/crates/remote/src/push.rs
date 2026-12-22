//! `sub sync`: a session uploads only the transcripts it needs, so a
//! project's older local history goes to the archive here, when the user
//! asks. The same requests, in the same order, as the Go client's.

use std::collections::HashMap;
use std::fs::File;
use std::io::{self, Read as _, Seek as _, SeekFrom, Write as _};
use std::path::{Component, Path, PathBuf};
use std::time::Duration;

use flate2::Compression;
use flate2::write::GzEncoder;
use reqwest::{Method, StatusCode};
use serde::Serialize;
use serde::de::DeserializeOwned;
use sub_gate::{
    MAX_MANIFEST_FILES, TranscriptError, TranscriptMirror, TranscriptNeed, local_transcripts,
    project_key, transcript_title,
};
use sub_wire::config::ClientConfig;
use sub_wire::proto::{
    self, TRANSCRIPTS_APPEND_PATH, TRANSCRIPTS_PLAN_PATH, TranscriptsAppendRequest,
    TranscriptsAppendResponse, TranscriptsPlanRequest, TranscriptsPlanResponse,
};
use sub_wire::{Base64, Secret};

use crate::account::{NO_TOKEN, call, secret_url};

const TITLE_CHARS: usize = 60;

/// What a diverged file is skipped with; the Go client's words.
pub const DIVERGED: &str = "local transcript does not continue the archive's copy";

/// One local session the archive has less of.
#[derive(Clone, Debug)]
pub struct PushSession {
    pub id: String,
    /// The first thing the user typed.
    pub title: Option<String>,
    /// What is left to send, nested files included.
    pub bytes: i64,
    /// Unix seconds of the newest file.
    pub mtime: i64,
    need: Vec<proto::TranscriptNeed>,
}

/// Uploads one project's local transcripts.
#[derive(Clone)]
pub struct Pusher {
    pub agent: String,
    server: String,
    token: Secret,
    key: Secret,
    /// The project folder, absolute.
    pub cwd: PathBuf,
    /// `None`: the user's home.
    pub home: Option<PathBuf>,
}

impl Pusher {
    /// Sets up `sub sync` for `cwd` from the client config.
    pub fn new(config: &ClientConfig, cwd: &Path) -> Result<Pusher, String> {
        if config.token.is_empty() {
            return Err(NO_TOKEN.into());
        }
        if config.transcript.key.is_empty() {
            return Err("no transcript key: run `sub login` first".into());
        }
        Ok(Pusher {
            agent: "claude".into(),
            server: config.server.clone(),
            token: config.token.clone(),
            key: config.transcript.key.clone(),
            cwd: absolute(cwd).map_err(|e| e.to_string())?,
            home: None,
        })
    }

    fn home(&self) -> PathBuf {
        self.home
            .clone()
            .or_else(std::env::home_dir)
            .unwrap_or_default()
    }

    fn mirror(&self) -> TranscriptMirror {
        TranscriptMirror::new(&self.home(), &self.cwd, &self.agent)
    }

    fn project(&self) -> String {
        project_key(&self.agent, &self.cwd)
    }

    /// The project's local sessions the archive has less of, most recent
    /// first.
    pub async fn plan(&self) -> Result<Vec<PushSession>, String> {
        let this = self.clone();
        let listed = tokio::task::spawn_blocking(move || this.local_files()).await;
        let files = listed.map_err(|_| "reading the transcripts crashed".to_string())?;
        if files.is_empty() {
            return Ok(Vec::new());
        }
        let by_name: HashMap<String, proto::TranscriptFile> = files
            .iter()
            .map(|f| (format!("{}/{}", f.session_id, f.subpath), f.clone()))
            .collect();
        let request = TranscriptsPlanRequest {
            key: self.key.clone(),
            agent: self.agent.clone(),
            project: self.project(),
            files,
        };
        let answer: TranscriptsPlanResponse = self.post(TRANSCRIPTS_PLAN_PATH, &request).await?;
        let mirror = self.mirror();
        let mut sessions: Vec<PushSession> = Vec::new();
        for need in answer.need {
            let Some(file) = by_name.get(&format!("{}/{}", need.session_id, need.subpath)) else {
                continue;
            };
            let at = match sessions.iter().position(|s| s.id == need.session_id) {
                Some(at) => at,
                None => {
                    let title = mirror
                        .native_path(&self.agent, &need.session_id, "")
                        .ok()
                        .and_then(|path| transcript_title(&path, TITLE_CHARS));
                    sessions.push(PushSession {
                        id: need.session_id.clone(),
                        title,
                        bytes: 0,
                        mtime: 0,
                        need: Vec::new(),
                    });
                    sessions.len() - 1
                }
            };
            let session = &mut sessions[at];
            session.bytes += file.size - need.offset;
            session.mtime = session.mtime.max(file.mtime);
            session.need.push(need);
        }
        sessions.sort_by_key(|s| std::cmp::Reverse(s.mtime));
        Ok(sessions)
    }

    /// The files of the hello, each cut to its last whole line: a
    /// half-written last line is not news. Blocks.
    fn local_files(&self) -> Vec<proto::TranscriptFile> {
        let mirror = self.mirror();
        local_transcripts(&self.home(), &self.agent, &self.cwd, MAX_MANIFEST_FILES)
            .into_iter()
            .map(|f| {
                let size = match mirror.native_path(&self.agent, &f.session_id, &f.subpath) {
                    Ok(path) => complete_len(&path, f.size),
                    Err(_) => f.size,
                };
                proto::TranscriptFile {
                    session_id: f.session_id,
                    subpath: f.subpath,
                    size,
                    mtime: f.mtime,
                }
            })
            .collect()
    }

    /// Uploads one planned session's files; `progress` gets the bytes sent
    /// so far. A file whose start differs from the archive's copy is
    /// skipped and named in the error.
    pub async fn push(
        &self,
        session: &PushSession,
        mut progress: impl FnMut(i64) + Send + 'static,
    ) -> Result<(), String> {
        let this = self.clone();
        let needs = session.need.clone();
        let runtime = tokio::runtime::Handle::current();
        let pushed = tokio::task::spawn_blocking(move || {
            let mirror = this.mirror();
            let mut sent = 0;
            let mut skipped = Vec::new();
            for need in needs {
                let base = sent;
                let mut post = |offset: i64, data: &[u8]| {
                    let append = this.append(&need, offset, data);
                    runtime.block_on(append).map_err(io::Error::other)
                };
                let mut told = |done: i64| {
                    sent = base + done;
                    progress(sent);
                };
                let local = TranscriptNeed {
                    session_id: need.session_id.clone(),
                    subpath: need.subpath.clone(),
                    offset: need.offset,
                    prefix_sha256: need.prefix_sha256.clone(),
                };
                match mirror.push(&local, &mut post, &mut told) {
                    Ok(()) => {}
                    Err(TranscriptError::Diverged(_)) => {
                        let name = Path::new(&need.session_id).join(&need.subpath);
                        let name = name.to_string_lossy();
                        skipped.push(name.trim_end_matches('/').to_string());
                    }
                    Err(e) => return Err(e.to_string()),
                }
            }
            if !skipped.is_empty() {
                return Err(format!("{DIVERGED}: {}", skipped.join(", ")));
            }
            Ok(())
        });
        pushed.await.map_err(|_| "uploading crashed".to_string())?
    }

    async fn append(
        &self,
        need: &proto::TranscriptNeed,
        offset: i64,
        data: &[u8],
    ) -> Result<i64, String> {
        let mut gz = GzEncoder::new(Vec::new(), Compression::default());
        gz.write_all(data).map_err(|e| e.to_string())?;
        let gz = gz.finish().map_err(|e| e.to_string())?;
        let request = TranscriptsAppendRequest {
            key: self.key.clone(),
            agent: self.agent.clone(),
            project: self.project(),
            session_id: need.session_id.clone(),
            subpath: need.subpath.clone(),
            offset,
            encoding: "gzip".into(),
            data_b64: Base64::encode(gz),
        };
        let answer: TranscriptsAppendResponse =
            self.post(TRANSCRIPTS_APPEND_PATH, &request).await?;
        Ok(answer.offset)
    }

    async fn post<In: Serialize, Out: DeserializeOwned>(
        &self,
        path: &str,
        request: &In,
    ) -> Result<Out, String> {
        let url = secret_url(&self.server, path)?;
        let body = serde_json::to_vec(request).map_err(|e| e.to_string())?;
        let timeout = Duration::from_secs(5 * 60);
        let answer = call(Method::POST, url, &self.token, Some(body), timeout, 1 << 20).await?;
        match answer.status {
            StatusCode::OK => sub_wire::json::from_slice(&answer.body)
                .map_err(|e| crate::error::plain(&e.to_string())),
            StatusCode::UNAUTHORIZED => Err("the server refused the API token".into()),
            StatusCode::NOT_FOUND => {
                Err("this server keeps no transcripts (or does not know `sub sync` yet)".into())
            }
            _ => Err(format!("{}: {}", answer.status_line(), answer.text())),
        }
    }
}

/// `path` from the current folder, with `.` and `..` resolved by name, as
/// Go's `filepath.Abs` does.
fn absolute(path: &Path) -> io::Result<PathBuf> {
    let joined = std::path::absolute(path)?;
    let mut clean = PathBuf::new();
    for part in joined.components() {
        match part {
            Component::ParentDir => {
                clean.pop();
            }
            Component::CurDir => {}
            part => clean.push(part),
        }
    }
    Ok(clean)
}

/// Where the last whole line of the file's first `size` bytes ends.
pub fn complete_len(path: &Path, size: i64) -> i64 {
    let Ok(mut file) = File::open(path) else {
        return size;
    };
    let mut buf = vec![0; 64 << 10];
    let mut end = size;
    while end > 0 {
        let start = (end - buf.len() as i64).max(0);
        let part = &mut buf[..(end - start) as usize];
        let read = file
            .seek(SeekFrom::Start(start as u64))
            .and_then(|_| file.read_exact(part));
        if read.is_err() {
            return size;
        }
        if let Some(i) = memrchr(part) {
            return start + i as i64 + 1;
        }
        end = start;
    }
    0
}

fn memrchr(bytes: &[u8]) -> Option<usize> {
    bytes.iter().rposition(|b| *b == b'\n')
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_whole_lines_are_counted() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("t.jsonl");
        std::fs::write(&path, b"{\"a\":1}\n{\"b\":2}\n{\"half\":").unwrap();
        assert_eq!(complete_len(&path, 24), 16);
        assert_eq!(complete_len(&path, 16), 16);
        assert_eq!(complete_len(&path, 7), 0);
        assert_eq!(complete_len(&dir.path().join("none"), 9), 9);
        let long = [vec![b'x'; 70 << 10], b"\n".to_vec(), vec![b'y'; 70 << 10]].concat();
        std::fs::write(&path, &long).unwrap();
        let size = long.len() as i64;
        assert_eq!(complete_len(&path, size), (70 << 10) + 1);
    }

    #[test]
    fn a_project_folder_is_named_as_go_names_it() {
        let cwd = std::env::current_dir().unwrap();
        assert_eq!(absolute(Path::new("a/../b/./c")).unwrap(), cwd.join("b/c"));
        // On Windows a path without a drive is on the current one.
        let root = cwd.ancestors().last().unwrap();
        assert_eq!(absolute(Path::new("/x/y/..")).unwrap(), root.join("x"));
    }
}
