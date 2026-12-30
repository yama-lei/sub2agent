//! Session transcripts in the folders the agents' own programs use, so a
//! session can go on locally. Every name in a transcript frame is chosen by
//! the server and could point anywhere; see [`TranscriptMirror`].

use std::collections::{BTreeMap, HashMap};
use std::fs::File;
use std::io::{self, Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};
use std::sync::Mutex;

use base64::Engine;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest, Sha256};

use crate::gopath::clean;
use crate::ids::{valid_session_id, valid_subpath};
use crate::locate::{Access, Kind, Last, Located, Modes, locate};
use crate::runtime::lock;
use crate::sanitize::hex;
use crate::text::{failed, lossy};

/// The most files a hello may list (the server's limit).
pub const MAX_MANIFEST_FILES: usize = 5000;
/// One uploaded chunk before compression: small, so typing and keep-alives
/// get through in between on a slow link.
const UPLOAD_CHUNK: u64 = 256 << 10;
/// One chunk of a push, and the most when a single line is longer.
const PUSH_CHUNK: u64 = 4 << 20;
const PUSH_MAX_CHUNK: u64 = 16 << 20;

const MODES: Modes = Modes {
    dir: 0o700,
    file: 0o600,
};

#[derive(Debug, thiserror::Error)]
pub enum TranscriptError {
    /// The server named something outside this session's transcripts.
    #[error("{0}")]
    Refused(String),
    /// The session went on in two places. The file is left as it is.
    #[error("local transcript does not match the server's: {0}")]
    Diverged(String),
    #[error("{0}")]
    Failed(String),
    /// What the caller's own `send` or `post` returned.
    #[error(transparent)]
    Send(io::Error),
}

type Result<T> = std::result::Result<T, TranscriptError>;

/// Lines from the server to add to a local transcript (`transcript_sync`).
#[derive(Clone, Debug, Default, Deserialize)]
pub struct TranscriptAppend {
    pub agent: String,
    pub session_id: String,
    #[serde(default)]
    pub subpath: String,
    /// The length the local file must have.
    pub offset: i64,
    /// When set, the hash of those first bytes.
    #[serde(default)]
    pub prefix_sha256: String,
    pub lines: Vec<String>,
}

/// What the server lacks of a local transcript.
#[derive(Clone, Debug, Default, Deserialize)]
pub struct TranscriptNeed {
    pub session_id: String,
    #[serde(default)]
    pub subpath: String,
    pub offset: i64,
    #[serde(default)]
    pub prefix_sha256: String,
}

/// Part of a local transcript for the server (`transcript_upload`).
#[derive(Clone, Debug, Default, PartialEq, Serialize)]
pub struct TranscriptUpload {
    pub agent: String,
    pub session_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub subpath: String,
    pub offset: i64,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub data_b64: String,
    /// `gzip` or empty. Offsets and hashes count the uncompressed bytes.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub encoding: String,
    #[serde(rename = "final", skip_serializing_if = "std::ops::Not::not")]
    pub last: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub sha256: String,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub skip: bool,
}

/// One local transcript, as listed in the hello.
#[derive(Clone, Debug, PartialEq, Serialize)]
pub struct TranscriptFile {
    pub session_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub subpath: String,
    pub size: i64,
    pub mtime: i64,
}

/// The folder name Claude Code uses for a project.
pub fn claude_project_key(cwd: &Path) -> String {
    let real = locate(cwd, Last::Follow)
        .ok()
        .filter(|l| l.kind != Kind::Missing)
        .map(|l| l.real);
    let path = real
        .as_deref()
        .unwrap_or(cwd)
        .as_os_str()
        .as_encoded_bytes();
    let mut name: String = lossy(path)
        .chars()
        .map(|c| if c.is_ascii_alphanumeric() { c } else { '-' })
        .collect();
    if name.len() <= 200 {
        return name;
    }
    let hash = path.iter().fold(0i32, |h, b| {
        (h << 5).wrapping_sub(h).wrapping_add(i32::from(*b))
    });
    name.truncate(200);
    format!("{name}-{:x}", hash.unsigned_abs())
}

/// Reads and writes the transcripts of one session's agent.
///
/// It accepts only that agent, checked session ids and subpaths, and places
/// that are really inside the agent's own session folder.
pub struct TranscriptMirror {
    home: PathBuf,
    cwd: PathBuf,
    agent: String,
    /// Send uploads compressed (the server said it takes them).
    pub gzip: bool,
    /// The file of each codex session, fixed when first needed.
    codex: Mutex<HashMap<String, PathBuf>>,
}

impl TranscriptMirror {
    pub fn new(home: &Path, cwd: &Path, agent: &str) -> Self {
        TranscriptMirror {
            home: clean(home),
            cwd: cwd.to_path_buf(),
            agent: agent.into(),
            gzip: false,
            codex: Mutex::default(),
        }
    }

    /// Verify the recorded workspace before accepting an upload request.
    pub fn matches_workspace(&self, agent: &str, id: &str, cwd: &Path) -> bool {
        matches!(agent, "codex" | "pi" | "omp")
            && self
                .find(agent, id, "")
                .ok()
                .and_then(|(p, _)| native_header(&p, agent, cwd))
                .as_deref()
                == Some(id)
    }

    pub fn native_path(&self, agent: &str, session_id: &str, subpath: &str) -> Result<PathBuf> {
        self.place(agent, session_id, subpath).map(|(_, dst)| dst)
    }

    fn place(&self, agent: &str, sid: &str, sub: &str) -> Result<(PathBuf, PathBuf)> {
        let refuse = |why: String| Err(TranscriptError::Refused(why));
        if self.agent.is_empty() || agent != self.agent {
            return refuse(format!(
                "transcript for agent {agent:?} does not belong to this {:?} session",
                self.agent
            ));
        }
        if !valid_session_id(sid) {
            return refuse(format!("invalid session id {:?}", short(sid)));
        }
        if !sub.is_empty() && !valid_subpath(sub) {
            return refuse(format!("invalid transcript subpath {:?}", short(sub)));
        }
        if !self.home.is_absolute() {
            return refuse("no home directory for transcript mirror".into());
        }
        let root = match agent {
            "claude" => self
                .home
                .join(".claude")
                .join("projects")
                .join(claude_project_key(&self.cwd)),
            "codex" if !sub.is_empty() => {
                return refuse(format!(
                    "codex transcripts have no nested files (got {:?})",
                    short(sub)
                ));
            }
            "pi" | "omp" if sid.len() != 36 => self
                .home
                .join(".local/share/sub2agent/sessions")
                .join(agent),
            "pi" | "omp" if !sub.is_empty() => {
                return refuse("unexpected nested transcript".into());
            }
            "codex" | "pi" | "omp" => history_root(&self.home, agent),
            _ => self
                .home
                .join(".local/share/sub2agent/sessions")
                .join(agent),
        };
        let dst = match agent {
            "codex" => self.codex_rollout(&root, sid),
            "pi" | "omp" if sid.len() == 36 => {
                let mut known = lock(&self.codex);
                known
                    .entry(sid.into())
                    .or_insert_with(|| {
                        history_files(&root, agent)
                            .into_iter()
                            .find(|p| native_header(p, agent, &self.cwd).as_deref() == Some(sid))
                            .unwrap_or_else(|| {
                                let folder = self
                                    .cwd
                                    .to_string_lossy()
                                    .trim_start_matches('/')
                                    .replace(['/', '\\', ':'], "-");
                                root.join(format!("--{folder}--")).join(format!(
                                    "{}_{sid}.jsonl",
                                    chrono::Utc::now().format("%Y-%m-%dT%H-%M-%S-%3fZ")
                                ))
                            })
                    })
                    .clone()
            }
            _ if sub.is_empty() => root.join(format!("{sid}.jsonl")),
            _ => root.join(sid).join(sub),
        };
        if dst == root || !clean(&dst).starts_with(&root) {
            return refuse(format!(
                "transcript path {} escapes {}",
                dst.display(),
                root.display()
            ));
        }
        Ok((root, dst))
    }

    /// The file this session already has here, else a new name.
    fn codex_rollout(&self, root: &Path, sid: &str) -> PathBuf {
        let mut known = lock(&self.codex);
        if let Some(p) = known.get(sid) {
            return p.clone();
        }
        let p = existing_rollout(root, sid).unwrap_or_else(|| {
            // Codex names them in local time.
            let now = chrono::Local::now();
            root.join(now.format("%Y").to_string())
                .join(now.format("%m").to_string())
                .join(now.format("%d").to_string())
                .join(format!(
                    "rollout-{}-{sid}.jsonl",
                    now.format("%Y-%m-%dT%H-%M-%S")
                ))
        });
        known.insert(sid.into(), p.clone());
        p
    }

    /// Where the file really is. A link below the session folder could lead
    /// to any file of the user; the folder itself may be one.
    fn find(&self, agent: &str, sid: &str, sub: &str) -> Result<(PathBuf, Located)> {
        let (root, dst) = self.place(agent, sid, sub)?;
        let seek = |p: &Path| {
            locate(p, Last::Follow).map_err(|e| TranscriptError::Refused(failed("verify", p, &e)))
        };
        let (top, loc) = (seek(&root)?, seek(&dst)?);
        let inside = match top.id() {
            Some(id) => loc.is_within(&id),
            None => loc.real.starts_with(&top.real),
        };
        if !inside {
            return Err(TranscriptError::Refused(format!(
                "transcript path {} leads outside {}",
                dst.display(),
                root.display()
            )));
        }
        Ok((dst, loc))
    }

    /// Adds lines where the local file ends exactly where the server's copy
    /// does, so two histories are never mixed.
    pub fn append(&self, p: &TranscriptAppend) -> Result<PathBuf> {
        let (dst, loc) = self.find(&p.agent, &p.session_id, &p.subpath)?;
        if p.lines.is_empty() {
            return Ok(dst);
        }
        let Ok(offset) = u64::try_from(p.offset) else {
            return Err(TranscriptError::Refused(format!(
                "transcript offset {}",
                p.offset
            )));
        };
        let failed = |e| TranscriptError::Failed(failed("open", &dst, &e));
        let mut f = match loc.kind {
            Kind::Missing if offset == 0 => {
                Some(loc.create(MODES, Access::ReadWrite).map_err(failed)?)
            }
            Kind::Missing => None,
            _ => Some(loc.open(Access::ReadWrite).map_err(failed)?),
        };
        let size = match &f {
            Some(f) => f.metadata().map_err(failed)?.len(),
            None => 0,
        };
        let Some(f) = f.as_mut().filter(|_| size == offset) else {
            let why = format!(
                "{} is {size} bytes, the server continues it at {offset}",
                dst.display()
            );
            return Err(TranscriptError::Diverged(why));
        };
        if !p.prefix_sha256.is_empty()
            && hex(&hash(f, offset).map_err(failed)?.finalize()) != p.prefix_sha256
        {
            return Err(TranscriptError::Diverged(dst.display().to_string()));
        }
        let text = p.lines.join("\n") + "\n";
        f.seek(SeekFrom::Start(offset)).map_err(failed)?;
        if let Err(e) = f.write_all(text.as_bytes()) {
            // Half a chunk would put the file out of step for good.
            let _ = f.set_len(offset);
            return Err(failed(e));
        }
        Ok(dst)
    }

    /// Sends what the server asked for, up to the last complete line. When
    /// the local file does not start like the server's copy, or there is
    /// nothing to send, it sends a single skip.
    pub fn upload(
        &self,
        need: &TranscriptNeed,
        send: &mut dyn FnMut(TranscriptUpload) -> io::Result<()>,
    ) -> Result<()> {
        let frame = TranscriptUpload {
            agent: self.agent.clone(),
            session_id: need.session_id.clone(),
            subpath: need.subpath.clone(),
            offset: need.offset,
            ..TranscriptUpload::default()
        };
        let (_, loc) = self.find(&self.agent, &need.session_id, &need.subpath)?;
        let Some((mut f, mut sum, mut pos, end)) = loc
            .open(Access::Read)
            .ok()
            .and_then(|f| upload_range(f, need))
        else {
            return send(TranscriptUpload {
                last: true,
                skip: true,
                ..frame
            })
            .map_err(TranscriptError::Send);
        };
        while pos < end {
            let n = (end - pos).min(UPLOAD_CHUNK);
            let Ok(buf) = read_at(&mut f, pos, n) else {
                let skip = TranscriptUpload {
                    offset: pos as i64,
                    last: true,
                    skip: true,
                    ..frame
                };
                return send(skip).map_err(TranscriptError::Send);
            };
            sum.update(&buf);
            let mut part = TranscriptUpload {
                offset: pos as i64,
                ..frame.clone()
            };
            let data = if self.gzip {
                part.encoding = "gzip".into();
                let mut z =
                    flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::default());
                z.write_all(&buf)
                    .and_then(|()| z.finish())
                    .map_err(|e| TranscriptError::Failed(e.to_string()))?
            } else {
                buf
            };
            part.data_b64 = base64::engine::general_purpose::STANDARD.encode(data);
            pos += n;
            if pos == end {
                part.last = true;
                part.sha256 = hex(&sum.clone().finalize());
            }
            send(part).map_err(TranscriptError::Send)?;
        }
        Ok(())
    }

    /// Sends a local transcript to the archive in whole lines. `post` adds a
    /// chunk at an offset and returns the archive's new size; `progress`
    /// gets the bytes sent so far.
    pub fn push(
        &self,
        need: &TranscriptNeed,
        post: &mut dyn FnMut(i64, &[u8]) -> io::Result<i64>,
        progress: &mut dyn FnMut(i64),
    ) -> Result<()> {
        let (dst, loc) = self.find(&self.agent, &need.session_id, &need.subpath)?;
        let failed = |e| TranscriptError::Failed(failed("read", &dst, &e));
        let mut f = loc.open(Access::Read).map_err(failed)?;
        let size = f.metadata().map_err(failed)?.len();
        let diverged = || Err(TranscriptError::Diverged(dst.display().to_string()));
        let Some(start) = u64::try_from(need.offset).ok().filter(|o| *o <= size) else {
            return diverged();
        };
        if start > 0 && hex(&hash(&mut f, start).map_err(failed)?.finalize()) != need.prefix_sha256
        {
            return diverged();
        }
        let end = last_line_end(&mut f, start, size).unwrap_or(start);
        let mut pos = start;
        while pos < end {
            let mut buf = read_at(&mut f, pos, (end - pos).min(PUSH_CHUNK)).map_err(failed)?;
            let mut cut = memchr::memrchr(b'\n', &buf);
            if cut.is_none() {
                // A line longer than a chunk goes whole, up to the limit.
                buf = read_at(&mut f, pos, (end - pos).min(PUSH_MAX_CHUNK)).map_err(failed)?;
                cut = memchr::memchr(b'\n', &buf);
            }
            let Some(cut) = cut else {
                let why = format!("{}: a line over {PUSH_MAX_CHUNK} bytes", dst.display());
                return Err(TranscriptError::Failed(why));
            };
            let next = post(pos as i64, &buf[..=cut]).map_err(TranscriptError::Send)?;
            let want = pos + cut as u64 + 1;
            if next != want as i64 {
                let why = format!(
                    "{}: the server is at {next}, expected {want}",
                    dst.display()
                );
                return Err(TranscriptError::Failed(why));
            }
            pos = want;
            progress((pos - start) as i64);
        }
        Ok(())
    }
}

fn short(s: &str) -> String {
    s.chars().take(80).collect()
}

fn existing_rollout(root: &Path, sid: &str) -> Option<PathBuf> {
    let end = format!("-{sid}.jsonl");
    let mut dirs = vec![root.to_path_buf()];
    for _ in 0..3 {
        let below = |d: PathBuf| {
            let entries = locate(&d, Last::Follow)
                .and_then(|l| l.dir())
                .and_then(|l| l.entries())
                .unwrap_or_default();
            entries
                .into_iter()
                .filter(|e| e.kind == Kind::Dir)
                .map(move |e| d.join(e.name))
        };
        dirs = dirs.into_iter().flat_map(below).collect();
    }
    let files = dirs.into_iter().flat_map(|d| {
        let entries = locate(&d, Last::Follow)
            .and_then(|l| l.dir())
            .and_then(|l| l.entries())
            .unwrap_or_default();
        entries.into_iter().map(move |e| d.join(e.name))
    });
    files
        .filter(|p| {
            let name = p
                .file_name()
                .and_then(|n| n.to_str())
                .and_then(|n| n.strip_prefix("rollout-"));
            name.is_some_and(|n| n.ends_with(&end))
        })
        .max()
}

fn read_at(f: &mut File, pos: u64, n: u64) -> io::Result<Vec<u8>> {
    f.seek(SeekFrom::Start(pos))?;
    let mut buf = vec![0; n as usize];
    f.read_exact(&mut buf)?;
    Ok(buf)
}

/// The running hash of the first `n` bytes.
fn hash(f: &mut File, n: u64) -> io::Result<Sha256> {
    f.seek(SeekFrom::Start(0))?;
    let mut h = Sha256::new();
    let mut left = n;
    let mut buf = [0; 64 * 1024];
    while left > 0 {
        let want = usize::try_from(left.min(buf.len() as u64)).unwrap_or(buf.len());
        let got = f.read(&mut buf[..want])?;
        if got == 0 {
            return Err(io::ErrorKind::UnexpectedEof.into());
        }
        h.update(&buf[..got]);
        left -= got as u64;
    }
    Ok(h)
}

/// The part to upload, with the hash of what is before it; `None` to skip.
fn upload_range(mut f: File, need: &TranscriptNeed) -> Option<(File, Sha256, u64, u64)> {
    let start = u64::try_from(need.offset).ok()?;
    let size = f.metadata().ok()?.len();
    if size <= start {
        return None;
    }
    let sum = hash(&mut f, start).ok()?;
    if start > 0 && hex(&sum.clone().finalize()) != need.prefix_sha256 {
        return None;
    }
    let end = last_line_end(&mut f, start, size)?;
    Some((f, sum, start, end))
}

/// The end of the last complete line in `from..size`: a line still being
/// written is not sent.
fn last_line_end(f: &mut File, from: u64, size: u64) -> Option<u64> {
    let mut end = size;
    while end > from {
        let start = end.saturating_sub(64 << 10).max(from);
        let buf = read_at(f, start, end - start).ok()?;
        if let Some(i) = memchr::memrchr(b'\n', &buf) {
            return Some(start + i as u64 + 1);
        }
        end = start;
    }
    None
}

/// The newest `limit` sessions of this project with their nested files, for
/// the hello. Only claude keeps one folder per project.
pub fn local_transcripts(
    home: &Path,
    agent: &str,
    cwd: &Path,
    limit: usize,
) -> Vec<TranscriptFile> {
    if !matches!(agent, "claude" | "pi" | "omp" | "codex") || !home.is_absolute() {
        return Vec::new();
    }
    let dir = home
        .join(".claude")
        .join("projects")
        .join(claude_project_key(cwd));
    let list = |d: &Path| {
        locate(d, Last::Follow)
            .and_then(|l| l.dir())
            .and_then(|l| l.entries())
            .unwrap_or_default()
    };
    let mut sessions: BTreeMap<String, Vec<TranscriptFile>> = BTreeMap::new();
    let mut add = |sid: &str, subpath: String, path: &Path| {
        let Ok(md) = path.symlink_metadata() else {
            return;
        };
        if !valid_session_id(sid)
            || (!subpath.is_empty() && !valid_subpath(&subpath))
            || !md.is_file()
        {
            return;
        }
        let mtime = md
            .modified()
            .ok()
            .and_then(|t| t.duration_since(std::time::UNIX_EPOCH).ok());
        sessions
            .entry(sid.into())
            .or_default()
            .push(TranscriptFile {
                session_id: sid.into(),
                subpath,
                size: md.len() as i64,
                mtime: mtime.map_or(0, |d| d.as_secs() as i64),
            });
    };
    if agent != "claude" {
        for path in history_files(&history_root(home, agent), agent) {
            if let Some(id) = native_header(&path, agent, cwd) {
                add(&id, String::new(), &path);
            }
        }
    } else {
        for e in list(&dir) {
            let Some(name) = e.name.to_str() else {
                continue;
            };
            if e.kind == Kind::Dir {
                let subs = dir.join(name).join("subagents");
                // Not through a link: it may lead to another project's files.
                if !matches!(locate(&subs, Last::Keep), Ok(l) if l.kind == Kind::Dir) {
                    continue;
                }
                for s in list(&subs) {
                    if let Some(file) = s.name.to_str().filter(|n| n.ends_with(".jsonl")) {
                        add(name, format!("subagents/{file}"), &subs.join(file));
                    }
                }
            } else if let Some(sid) = name.strip_suffix(".jsonl") {
                add(sid, String::new(), &dir.join(name));
            }
        }
    }
    let mut sessions: Vec<_> = sessions.into_values().collect();
    sessions.sort_by_key(|files| std::cmp::Reverse(files.iter().map(|f| f.mtime).max()));
    let mut out = Vec::new();
    for files in sessions.into_iter().take(limit) {
        if out.len() + files.len() > MAX_MANIFEST_FILES {
            break;
        }
        out.extend(files);
    }
    out
}

/// The first thing the user typed in a claude session file, cut to `max`
/// characters; `None` when its start holds none.
pub fn transcript_title(path: &Path, max: usize) -> Option<String> {
    let mut buf = Vec::new();
    File::open(path)
        .ok()?
        .take(256 << 10)
        .read_to_end(&mut buf)
        .ok()?;
    buf.split(|b| *b == b'\n').find_map(|line| {
        let rec: Value = serde_json::from_slice(line).ok()?;
        if rec["type"] != "user" || !matches!(rec["isMeta"], Value::Null | Value::Bool(false)) {
            return None;
        }
        let text = match &rec["message"]["content"] {
            Value::String(s) => s.as_str(),
            Value::Array(parts) => parts.iter().find(|p| p["type"] == "text")?["text"].as_str()?,
            _ => return None,
        };
        let text = text.split_whitespace().collect::<Vec<_>>().join(" ");
        if text.is_empty() || text.starts_with('<') {
            return None; // command output and other turns nobody typed
        }
        if text.chars().count() > max {
            return Some(
                text.chars()
                    .take(max.saturating_sub(1))
                    .chain(['…'])
                    .collect(),
            );
        }
        Some(text)
    })
}

/// Newer harnesses use the exact workspace spelling, including worktrees.
pub fn project_key(agent: &str, cwd: &Path) -> String {
    if agent == "claude" {
        return claude_project_key(cwd);
    }
    hex(&Sha256::digest(cwd.as_os_str().as_encoded_bytes()))
}

fn history_root(home: &Path, agent: &str) -> PathBuf {
    if agent == "codex" {
        home.join(".codex/sessions")
    } else {
        home.join(format!(".{agent}/agent/sessions"))
    }
}

pub(crate) fn history_files(root: &Path, agent: &str) -> Vec<PathBuf> {
    let mut dirs = vec![root.to_path_buf()];
    let depth = if agent == "codex" { 3 } else { 1 };
    for _ in 0..depth {
        let mut next = Vec::new();
        for d in dirs {
            if let Ok(entries) = locate(&d, Last::Follow)
                .and_then(|l| l.dir())
                .and_then(|d| d.entries())
            {
                next.extend(
                    entries
                        .into_iter()
                        .filter(|e| e.kind == Kind::Dir)
                        .map(|e| d.join(e.name)),
                );
            }
        }
        dirs = next;
    }
    let mut files = Vec::new();
    for d in dirs {
        if let Ok(entries) = locate(&d, Last::Follow)
            .and_then(|l| l.dir())
            .and_then(|d| d.entries())
        {
            for e in entries {
                let path = d.join(e.name);
                if path.extension().is_some_and(|ext| ext == "jsonl")
                    && path.symlink_metadata().is_ok_and(|m| m.is_file())
                {
                    files.push(path);
                }
            }
        }
    }
    files
}

fn native_header(path: &Path, agent: &str, cwd: &Path) -> Option<String> {
    Some(native_meta(path, agent, cwd)?["id"].as_str()?.into())
}

/// What a session file says about itself at its start, if it is one of
/// `agent` in exactly `cwd`.
pub(crate) fn native_meta(path: &Path, agent: &str, cwd: &Path) -> Option<Value> {
    use std::io::BufRead;
    let file = locate(path, Last::Keep).ok()?.open(Access::Read).ok()?;
    let mut line = String::new();
    let mut input = io::BufReader::new(file.take(1024 * 1024));
    input.read_line(&mut line).ok()?;
    let mut v: Value = serde_json::from_str(&line).ok()?;
    if agent == "omp" && v["type"] == "title" {
        line.clear();
        input.read_line(&mut line).ok()?;
        v = serde_json::from_str(&line).ok()?;
    }
    let meta = match (agent, text_kind(&v)) {
        ("codex", "session_meta") => v["payload"].take(),
        ("pi" | "omp", "session") => v,
        _ => return None,
    };
    let id = meta["id"].as_str()?;
    if id.len() != 36
        || meta["cwd"].as_str()? != cwd.to_str()?
        || !valid_session_id(id)
        || !path.file_stem()?.to_str()?.ends_with(id)
    {
        return None;
    }
    Some(meta)
}

fn text_kind(v: &Value) -> &str {
    v["type"].as_str().unwrap_or_default()
}
