//! The shell tool and background jobs.

use std::collections::HashMap;
use std::fs::File;
use std::io::{Read, Seek, SeekFrom};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use crate::proc::{Group, find_program};
use crate::runtime::{Cancel, lock};
use crate::text::{Clip, failed, lossy, reason, seconds};

struct Job {
    group: Group,
    log: File,
}

/// What the shell remembers between calls.
pub struct Shells {
    cwd: Mutex<PathBuf>,
    jobs: Mutex<(u32, HashMap<String, Job>)>,
}

fn bash(script: &str, cwd: &Path) -> Result<(Command, PathBuf), String> {
    let Some(bash) = find_program("bash") else {
        return Err("exec: \"bash\": executable file not found in $PATH".into());
    };
    // Said here, because a failed start does not tell what was missing.
    match cwd.metadata() {
        Ok(m) if m.is_dir() => {}
        Ok(_) => return Err(format!("chdir {}: not a directory", cwd.display())),
        Err(e) => return Err(failed("chdir", cwd, &e)),
    }
    let mut cmd = Command::new(&bash);
    // Bash puts this name before its error messages.
    #[cfg(unix)]
    std::os::unix::process::CommandExt::arg0(&mut cmd, "bash");
    cmd.arg("-c")
        .arg(script)
        .current_dir(cwd)
        .env("PWD", cwd)
        // The desktop sign-in is for the client, never a tool or job.
        .env_remove("SUB2AGENT_TOKEN")
        .env_remove("SUB2AGENT_HOST_CLOUD_SCOPE")
        .stdin(Stdio::null());
    Ok((cmd, bash))
}

/// `path` for use inside `'... "HERE" ...'`.
fn quote(path: &str) -> String {
    let mut out = String::new();
    for c in path.chars() {
        match c {
            '\'' => out.push_str("'\\''"),
            '\\' | '"' | '$' | '`' => out.extend(['\\', c]),
            c => out.push(c),
        }
    }
    out
}

impl Shells {
    pub fn new(cwd: PathBuf) -> Self {
        Shells {
            cwd: Mutex::new(cwd),
            jobs: Mutex::new((0, HashMap::new())),
        }
    }

    /// Runs a command to its end. Its folder is kept for the next call
    /// unless this call named one.
    pub fn run(
        &self,
        command: &str,
        workdir: Option<PathBuf>,
        timeout_ms: i64,
        cancel: &Cancel,
    ) -> Result<String, String> {
        let limit_ms = if timeout_ms > 0 {
            (timeout_ms as u64).clamp(1000, 600_000)
        } else {
            120_000
        };
        let cwd = workdir.clone().unwrap_or_else(|| lock(&self.cwd).clone());
        let pwd = tempfile::Builder::new()
            .prefix("sub2agent-pwd-")
            .tempfile()
            .map_err(|e| reason(&e))?;
        let Some(pwd_path) = pwd.path().to_str() else {
            return Err("the temporary directory has no valid name".into());
        };
        // The user's command starts on line 3, as line numbers in shell
        // errors have always counted.
        let script = format!(
            "exec 2>&1\ntrap 'pwd -P >| \"{}\"' EXIT\n{command}",
            quote(pwd_path)
        );
        let (mut cmd, bash) = bash(&script, &cwd)?;

        let (mut reader, writer) = std::io::pipe().map_err(|e| reason(&e))?;
        cmd.stdout(writer.try_clone().map_err(|e| reason(&e))?)
            .stderr(writer);
        let mut group = Group::spawn(&mut cmd).map_err(|e| failed("fork/exec", &bash, &e))?;
        // Closes our copies of the pipe, so it ends when the command does.
        drop(cmd);

        let out = Arc::new(Mutex::new(Clip::trimmed()));
        let closed = Arc::new(AtomicBool::new(false));
        let (out2, closed2) = (out.clone(), closed.clone());
        std::thread::spawn(move || {
            let mut buf = vec![0; 64 << 10];
            loop {
                match reader.read(&mut buf) {
                    Ok(n) if n > 0 => lock(&out2).push(&buf[..n]),
                    Err(e) if e.kind() == std::io::ErrorKind::Interrupted => {}
                    _ => break,
                }
            }
            closed2.store(true, Ordering::Release);
        });

        // The output of what the command left running belongs to it too.
        let mut done = move |g: &mut Group| closed.load(Ordering::Acquire) && g.ended().is_some();
        let end = Instant::now() + Duration::from_millis(limit_ms);
        let mut timed_out = false;
        while !done(&mut group) {
            timed_out = Instant::now() >= end;
            if timed_out || cancel.is_cancelled() {
                group.stop(&mut done);
                break;
            }
            std::thread::sleep(Duration::from_millis(5));
        }
        let exit = group
            .ended()
            .unwrap_or_else(|| Err("signal: killed".into()));
        group.reap();

        // Only a folder that exists: without one no later command could start.
        if workdir.is_none()
            && let Ok(next) = std::fs::read(pwd.path())
            && let next = to_path(next.strip_suffix(b"\n").unwrap_or(&next))
            && next.is_absolute()
            && next.is_dir()
        {
            *lock(&self.cwd) = next;
        }
        let out = lock(&out).text();
        match exit {
            _ if timed_out => Err(format!(
                "{out}\n[command timed out after {}]",
                seconds(limit_ms)
            )),
            Err(why) if out.is_empty() => Err(why),
            Err(why) => Err(format!("{out}\n[{why}]")),
            Ok(()) if out.is_empty() => Ok("(no output)".into()),
            Ok(()) => Ok(out),
        }
    }

    pub fn start(&self, command: &str, workdir: Option<PathBuf>) -> Result<String, String> {
        let cwd = workdir.unwrap_or_else(|| lock(&self.cwd).clone());
        let (mut cmd, bash) = bash(command, &cwd)?;
        let mut jobs = lock(&self.jobs);
        jobs.0 += 1;
        let id = format!("bg-{}", jobs.0);
        // Readable by the user only; a new name, so nobody can place a link
        // there first.
        let log = tempfile::Builder::new()
            .prefix(&format!("sub2agent-{id}-"))
            .suffix(".log")
            .append(true)
            .tempfile()
            .map_err(|e| reason(&e))?;
        let reader = log.reopen().map_err(|e| reason(&e))?;
        cmd.stdout(log.as_file().try_clone().map_err(|e| reason(&e))?);
        cmd.stderr(log.as_file().try_clone().map_err(|e| reason(&e))?);
        let group = Group::spawn(&mut cmd).map_err(|e| failed("fork/exec", &bash, &e))?;
        let (_, path) = log.keep().map_err(|e| reason(&e.error))?;
        let pid = group.id();
        jobs.1.insert(id.clone(), Job { group, log: reader });
        Ok(format!(
            "Background job started: {id} (pid={pid}, log={}). Use BashOutput with job_id=\"{id}\" to inspect.",
            path.display()
        ))
    }

    pub fn output(&self, id: &str) -> Result<String, String> {
        let mut jobs = lock(&self.jobs);
        let Some(job) = jobs.1.get_mut(id) else {
            return Err(format!("unknown background job: {id}"));
        };
        let status = match job.group.ended() {
            None => "running".to_string(),
            Some(Ok(())) => "exited (0)".into(),
            Some(Err(why)) => format!("exited: {why}"),
        };
        let log = read_log(&mut job.log).map_err(|e| reason(&e))?;
        Ok(format!("[{status}]\n{log}"))
    }

    /// Stops every job still running and waits until they are gone.
    pub fn kill_all(&self) {
        let jobs = std::mem::take(&mut lock(&self.jobs).1);
        std::thread::scope(|s| {
            for mut job in jobs.into_values() {
                s.spawn(move || {
                    if job.group.ended().is_none() {
                        job.group.stop(|g| g.ended().is_some());
                    }
                    job.group.reap();
                });
            }
        });
    }
}

/// The log, cut like other output without reading the middle.
fn read_log(f: &mut File) -> std::io::Result<String> {
    let max = crate::MAX_OUTPUT_CHARS;
    let mut read = |from: u64, n: usize| {
        let mut buf = Vec::new();
        f.seek(SeekFrom::Start(from))?;
        f.by_ref().take(n as u64).read_to_end(&mut buf)?;
        std::io::Result::Ok(buf)
    };
    let start = read(0, max + 1)?;
    if start.len() <= max {
        return Ok(lossy(&start));
    }
    let len = f.metadata()?.len();
    let (head, tail) = (max * 2 / 3, max / 3);
    let mut end = Vec::new();
    f.seek(SeekFrom::Start(len - tail as u64))?;
    f.by_ref().take(tail as u64).read_to_end(&mut end)?;
    Ok(format!(
        "{}\n\n[... {} bytes omitted ...]\n\n{}",
        lossy(&start[..head]),
        len - (head + tail) as u64,
        lossy(&end)
    ))
}

#[cfg(unix)]
fn to_path(b: &[u8]) -> PathBuf {
    use std::os::unix::ffi::OsStrExt;
    std::ffi::OsStr::from_bytes(b).into()
}

#[cfg(windows)]
fn to_path(b: &[u8]) -> PathBuf {
    let s = lossy(b);
    let s = s.trim();
    // Git's bash writes C:\x as /c/x.
    match s.as_bytes() {
        [b'/', d, rest @ ..]
            if d.is_ascii_alphabetic() && rest.first().is_none_or(|c| *c == b'/') =>
        {
            format!(
                "{}:{}",
                char::from(*d),
                if s.len() > 2 { &s[2..] } else { "/" }
            )
            .into()
        }
        _ => s.into(),
    }
}
