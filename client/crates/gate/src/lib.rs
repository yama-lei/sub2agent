//! Local path and command checks, and the tools a remote agent may run here.
//!
//! Nothing a server sends is trusted. Anything that cannot be parsed or
//! verified is refused. No UI and no network code belongs in this crate.
//!
//! - [`Gate`] decides which paths may be read or written, and hands out the
//!   verified location, so the check and the use are the same object.
//! - [`Runtime`] runs the tools the agent calls.
//! - [`collect_project_sync`] picks the project files the server may get.
//! - [`TranscriptMirror`] reads and writes session transcripts.

mod files;
mod gate;
mod gopath;
mod ids;
mod locate;
mod native;
mod patch;
mod proc;
mod runtime;
mod sanitize;
mod search;
mod shell;
mod sync;
mod syncpolicy;
mod text;
mod transcript;
mod winpath;

pub use gate::{Gate, Policy, Refused, Shell, inside_dir, sensitive_path};
pub use gopath::{clean as clean_path, glob_match};
pub use ids::{valid_session_id, valid_subpath};
pub use native::{NativeSession, native_root, native_sessions};
pub use proc::find_program;
pub use runtime::{Cancel, Runtime, ToolCall, ToolDef, ToolResult, default_profile_for_agent};
pub use sanitize::{MAX_TOOL_NAME_LEN, sanitize_tool_name};
pub use sync::{ProjectSync, SyncBundle, SyncFile, SyncSkill, collect_project_sync};
pub use transcript::{
    MAX_MANIFEST_FILES, TranscriptAppend, TranscriptError, TranscriptFile, TranscriptMirror,
    TranscriptNeed, TranscriptUpload, claude_project_key, local_transcripts, project_key,
    transcript_title,
};
pub use winpath::refuse_windows_path;

/// The most bytes of output one tool call returns.
pub const MAX_OUTPUT_CHARS: usize = 30_000;
/// The most lines one `Read` returns.
pub const MAX_READ_LINES: usize = 2000;
/// The most bytes of one line `Read` returns.
pub const MAX_LINE_CHARS: usize = 2000;
/// The most files one `Glob` returns.
pub const MAX_GLOB_RESULTS: usize = 200;
/// The largest image `Read` returns. The server closes a connection that
/// sends a frame over 32 MiB, and base64 adds a third.
pub const MAX_IMAGE_BYTES: u64 = 20 << 20;
