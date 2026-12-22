//! `Read`, `Write` and `Edit`.

use std::fs::File;
use std::io::{self, BufRead, BufReader, Read, Write};
use std::path::Path;

use base64::Engine;
use memchr::memmem;

use crate::gate::Gate;
use crate::locate::{Access, Kind, Last, Located, Modes};
use crate::runtime::{Cancel, Content};
use crate::text::{failed, lossy};
use crate::{MAX_IMAGE_BYTES, MAX_LINE_CHARS, MAX_READ_LINES};

const MODES: Modes = Modes {
    dir: 0o755,
    file: 0o644,
};

pub fn read(
    gate: &Gate,
    path: &str,
    offset: i64,
    limit: i64,
    cancel: &Cancel,
) -> Result<Content, String> {
    let path = gate.resolve(path).map_err(|e| e.to_string())?;
    let loc = gate.read(&path).map_err(|e| e.to_string())?;
    match loc.kind {
        Kind::Missing => return Err(format!("File does not exist: {}", path.display())),
        Kind::Dir => return Err(format!("EISDIR: cannot read directory: {}", path.display())),
        _ => {}
    }
    let f = loc
        .open(Access::Read)
        .map_err(|e| failed("open", &path, &e))?;
    let ext = path
        .extension()
        .map(|e| e.to_string_lossy().to_lowercase())
        .unwrap_or_default();
    let mime = match ext.as_str() {
        "png" => "image/png",
        "jpg" | "jpeg" => "image/jpeg",
        "gif" => "image/gif",
        "webp" => "image/webp",
        _ => {
            return read_lines(f, offset, limit, cancel)
                .map(Content::Text)
                .map_err(|e| failed("read", &path, &e));
        }
    };
    let mut raw = Vec::new();
    f.take(MAX_IMAGE_BYTES + 1)
        .read_to_end(&mut raw)
        .map_err(|e| failed("read", &path, &e))?;
    if raw.len() as u64 > MAX_IMAGE_BYTES {
        return Err(format!(
            "the image {} is larger than {} MiB",
            path.display(),
            MAX_IMAGE_BYTES >> 20
        ));
    }
    Ok(Content::Image {
        data: base64::engine::general_purpose::STANDARD.encode(raw),
        mime,
    })
}

/// Numbered lines from `offset` (from 1) on. Holds only what it returns, so
/// a huge file costs time but no memory.
fn read_lines(f: File, offset: i64, limit: i64, cancel: &Cancel) -> io::Result<String> {
    let start = offset.max(1) as u64;
    let limit = match usize::try_from(limit) {
        Ok(n) if n > 0 => n.min(MAX_READ_LINES),
        _ => MAX_READ_LINES,
    };
    let mut f = BufReader::with_capacity(64 << 10, f);
    let mut out: Vec<String> = Vec::new();
    let (mut lines, mut empty) = (0u64, true);
    // The line being read: its first bytes, and its full length.
    let (mut line, mut len) = (Vec::new(), 0usize);
    loop {
        if cancel.is_cancelled() {
            return Err(io::Error::other("cancelled"));
        }
        let buf = f.fill_buf()?;
        let eof = buf.is_empty();
        if eof && len == 0 {
            break;
        }
        empty = false;
        let end = memchr::memchr(b'\n', buf);
        let part = &buf[..end.unwrap_or(buf.len())];
        let keep = part.len().min(MAX_LINE_CHARS.saturating_sub(len));
        line.extend_from_slice(&part[..keep]);
        len += part.len();
        let used = part.len() + usize::from(end.is_some());
        f.consume(used);
        if end.is_none() && !eof {
            continue;
        }
        lines += 1;
        if lines >= start {
            let more = if len > MAX_LINE_CHARS { "…" } else { "" };
            out.push(format!("{lines:>6}\t{}{more}", lossy(&line)));
            if out.len() == limit {
                break;
            }
        }
        line.clear();
        len = 0;
        if eof {
            break;
        }
    }
    if empty {
        return Ok("(empty file)".into());
    }
    if out.is_empty() {
        return Ok(format!(
            "offset {start} exceeds file length ({lines} lines)"
        ));
    }
    Ok(out.join("\n"))
}

pub fn write(gate: &Gate, path: &str, content: &str) -> Result<String, String> {
    let path = gate.resolve(path).map_err(|e| e.to_string())?;
    let loc = gate.write(&path, Last::Follow).map_err(|e| e.to_string())?;
    put(&path, &loc, content.as_bytes())?;
    Ok(match loc.kind {
        Kind::Missing => format!("File created successfully at: {}", path.display()),
        _ => format!("The file {} has been updated successfully.", path.display()),
    })
}

/// Replaces the content of the checked file, or creates it.
pub fn put(path: &Path, loc: &Located, content: &[u8]) -> Result<(), String> {
    let f = match loc.kind {
        Kind::Missing if loc.under_file => {
            let file = path
                .ancestors()
                .nth(loc.missing().saturating_sub(1))
                .unwrap_or(path);
            return Err(format!("mkdir {}: not a directory", file.display()));
        }
        Kind::Missing => loc.create(MODES, Access::Write),
        // Emptied only now that it is known to be the checked file.
        _ => loc
            .open(Access::Write)
            .and_then(|f| f.set_len(0).map(|()| f)),
    };
    let mut f = f.map_err(|e| failed("open", path, &e))?;
    f.write_all(content).map_err(|e| failed("write", path, &e))
}

pub fn get(path: &Path, loc: &Located) -> Result<Vec<u8>, String> {
    let op = if loc.kind == Kind::Dir {
        "read"
    } else {
        "open"
    };
    let mut f = loc.open(Access::Read).map_err(|e| failed(op, path, &e))?;
    let mut raw = Vec::new();
    f.read_to_end(&mut raw)
        .map_err(|e| failed("read", path, &e))?;
    Ok(raw)
}

pub fn edit(gate: &Gate, path: &str, old: &str, new: &str, all: bool) -> Result<String, String> {
    let path = gate.resolve(path).map_err(|e| e.to_string())?;
    let loc = gate.write(&path, Last::Follow).map_err(|e| e.to_string())?;
    if old == new {
        return Err("old_string and new_string are identical".into());
    }
    if old.is_empty() && loc.kind == Kind::Missing && !loc.under_file {
        put(&path, &loc, new.as_bytes())?;
        return Ok(format!("File created successfully at: {}", path.display()));
    }
    let raw = get(&path, &loc)?;
    if old.is_empty() {
        return Err("cannot create file with empty old_string: file already exists".into());
    }
    let count = memmem::find_iter(&raw, old).count();
    if count == 0 {
        return Err("old_string not found in file".into());
    }
    if count > 1 && !all {
        return Err(format!(
            "old_string matched {count} times; set replace_all=true or provide more context"
        ));
    }
    let mut out = Vec::with_capacity(raw.len());
    let mut at = 0;
    for i in memmem::find_iter(&raw, old) {
        out.extend_from_slice(&raw[at..i]);
        out.extend_from_slice(new.as_bytes());
        at = i + old.len();
    }
    out.extend_from_slice(&raw[at..]);
    put(&path, &loc, &out)?;
    Ok(format!(
        "Updated {} ({count} replacement(s)).",
        path.display()
    ))
}

/// Pi edits refer to the original file. Validate every range before writing.
pub fn edit_many(gate: &Gate, path: &str, edits: &[serde_json::Value]) -> Result<String, String> {
    if edits.is_empty() {
        return Err("edits is required".into());
    }
    let path = gate.resolve(path).map_err(|e| e.to_string())?;
    let loc = gate.write(&path, Last::Follow).map_err(|e| e.to_string())?;
    let raw = get(&path, &loc)?;
    let mut changes = Vec::new();
    for edit in edits {
        let old = edit["oldText"]
            .as_str()
            .filter(|s| !s.is_empty())
            .ok_or("missing oldText")?;
        let new = edit["newText"].as_str().ok_or("missing newText")?;
        let start = memmem::find(&raw, old.as_bytes()).ok_or("oldText not found")?;
        if memmem::find(&raw[start + 1..], old.as_bytes()).is_some() {
            return Err("ambiguous oldText".into());
        }
        changes.push((start, start + old.len(), new));
    }
    changes.sort_unstable();
    let mut buf = Vec::new();
    let mut offset = 0;
    for (start, end, new) in changes {
        if start < offset {
            return Err("overlapping edits".into());
        }
        buf.extend_from_slice(&raw[offset..start]);
        buf.extend_from_slice(new.as_bytes());
        offset = end;
    }
    buf.extend_from_slice(&raw[offset..]);
    put(&path, &loc, &buf)?;
    Ok(format!(
        "Applied {} edits to {}",
        edits.len(),
        path.display()
    ))
}
