//! Session transcripts inside a session: what the server may mount, and the
//! lines it writes back.

use std::io;
use std::path::PathBuf;
use std::sync::Arc;

use sub_gate::{TranscriptAppend, TranscriptMirror, TranscriptNeed, project_key};
use sub_wire::config::ClientConfig;
use sub_wire::proto::{
    self, FrameType, TranscriptHello, TranscriptStatus, TranscriptSyncPayload, TranscriptWelcome,
};
use tokio::runtime::Handle;

use crate::link::{Link, frame};
use crate::session::Options;

/// How many local sessions a hello lists; the server mounts the most recent.
const LISTED_SESSIONS: usize = 500;

/// How this machine names things, so the server can turn sandbox paths into
/// ours, and, with cloud sync on, which of the project's sessions are
/// here; without it, only the session being resumed. Reads the transcript
/// folder: blocks.
pub(crate) fn hello(config: &ClientConfig, options: &Options) -> Option<TranscriptHello> {
    let home = options.home.as_deref()?;
    let mut hello = TranscriptHello {
        home: home.to_str()?.into(),
        rewrite_tool_names: config.transcript.rewrite_tool_names,
        ..TranscriptHello::default()
    };
    let synced = config.transcript.sync;
    if (synced || !options.resume_id.is_empty()) && keeps_files(&options.agent) {
        hello.sync = synced;
        hello.resume_local = true;
        hello.project = project_key(&options.agent, &options.cwd);
        let limit = if synced { LISTED_SESSIONS } else { usize::MAX };
        let files = sub_gate::local_transcripts(home, &options.agent, &options.cwd, limit);
        hello.files = files
            .into_iter()
            .filter(|f| synced || f.session_id == options.resume_id)
            .map(|f| proto::TranscriptFile {
                session_id: f.session_id,
                subpath: f.subpath,
                size: f.size,
                mtime: f.mtime,
            })
            .collect();
    }
    Some(hello)
}

/// Agents whose sessions are files that can be carried over.
pub(crate) fn keeps_files(agent: &str) -> bool {
    matches!(agent, "claude" | "pi" | "omp" | "codex")
}

pub(crate) struct Mirror {
    /// None without a home folder: there is no place for transcripts.
    files: Option<Arc<TranscriptMirror>>,
    write: bool,
    /// The hello asked for the archive.
    sync: bool,
    workspace: Option<(PathBuf, String)>,
}

impl Mirror {
    pub fn new(config: &ClientConfig, options: &Options, gzip: bool) -> Mirror {
        let files = options.home.as_deref().map(|home| {
            let mut files = TranscriptMirror::new(home, &options.cwd, &options.agent);
            files.gzip = gzip;
            Arc::new(files)
        });
        Mirror {
            files,
            write: config.transcript.mirror_local,
            sync: config.transcript.sync && keeps_files(&options.agent),
            workspace: (options.agent != "claude")
                .then(|| (options.cwd.clone(), options.agent.clone())),
        }
    }

    /// Adds the server's lines to the local file.
    pub async fn append(&self, sync: TranscriptSyncPayload) -> Result<(), String> {
        let Some(files) = self.files.clone().filter(|_| self.write) else {
            return Ok(());
        };
        let lines = TranscriptAppend {
            agent: sync.agent,
            session_id: sync.session_id,
            subpath: sync.subpath,
            offset: sync.offset,
            prefix_sha256: sync.prefix_sha256,
            lines: sync.lines,
        };
        match tokio::task::spawn_blocking(move || files.append(&lines)).await {
            Ok(done) => done.map(|_: PathBuf| ()).map_err(|e| e.to_string()),
            Err(_) => Err("writing it crashed".into()),
        }
    }

    /// Uploads what the welcome asked for. What the session needs before it
    /// starts goes up now; the rest in the background, chunk by chunk between
    /// the session's own frames, until this connection ends: the next session
    /// asks again. Returns what the user should know.
    pub async fn answer(&self, welcome: TranscriptWelcome, link: &Arc<Link>) -> Option<String> {
        // The session being resumed goes up all the same.
        let off = (self.sync && welcome.status != TranscriptStatus::On).then(|| {
            "cloud sync is off for this login on the server: \
             turn it on again under cloud sync in /settings"
                .to_string()
        });
        let files = self.files.clone()?;
        if let Some((cwd, agent)) = &self.workspace {
            let permitted = |n: &proto::TranscriptNeed| {
                n.subpath.is_empty() && files.matches_workspace(agent, &n.session_id, cwd)
            };
            if !welcome.need.iter().chain(&welcome.later).all(permitted) {
                return Some("refused request for unverified transcript".into());
            }
        }
        let uploaded = upload(files.clone(), welcome.need, link.clone()).await;
        if let Err(e) = uploaded {
            return Some(format!("transcript upload: {e}"));
        }
        if !welcome.later.is_empty() {
            tokio::spawn(upload(files, welcome.later, link.clone()));
        }
        off
    }
}

async fn upload(
    files: Arc<TranscriptMirror>,
    needs: Vec<proto::TranscriptNeed>,
    link: Arc<Link>,
) -> Result<(), String> {
    let runtime = Handle::current();
    let all = tokio::task::spawn_blocking(move || {
        for need in needs {
            let need = TranscriptNeed {
                session_id: need.session_id,
                subpath: need.subpath,
                offset: need.offset,
                prefix_sha256: need.prefix_sha256,
            };
            files.upload(&need, &mut |part| {
                let text =
                    frame(FrameType::TranscriptUpload, "", &part).map_err(io::Error::other)?;
                let sent = runtime.block_on(link.send(text));
                sent.map_err(|_| io::Error::other("the connection was lost"))
            })?;
        }
        Ok::<(), sub_gate::TranscriptError>(())
    });
    match all.await {
        Ok(done) => done.map_err(|e| e.to_string()),
        Err(_) => Err("reading it crashed".into()),
    }
}
