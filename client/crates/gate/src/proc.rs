//! Child processes in a group of their own, so stopping one stops everything
//! it started.

use std::path::PathBuf;
use std::process::{Child, Command};
use std::time::{Duration, Instant};

/// Finds a program in the absolute folders of `PATH`. A relative one would
/// be looked up in a folder the agent can write to.
pub fn find_program(name: &str) -> Option<PathBuf> {
    let name = format!("{name}{}", std::env::consts::EXE_SUFFIX);
    std::env::split_paths(&std::env::var_os("PATH")?)
        .filter(|d| d.is_absolute())
        .map(|d| d.join(&name))
        .find(|p| runnable(p))
}

#[cfg(unix)]
fn runnable(p: &std::path::Path) -> bool {
    use std::os::unix::fs::PermissionsExt;
    p.metadata()
        .is_ok_and(|m| m.is_file() && m.permissions().mode() & 0o111 != 0)
}

#[cfg(windows)]
fn runnable(p: &std::path::Path) -> bool {
    p.is_file()
}

/// How a process ended: `Err` holds the reason, as Go words it.
pub type Exit = Result<(), String>;

pub struct Group {
    child: Child,
}

impl Group {
    pub fn spawn(cmd: &mut Command) -> std::io::Result<Group> {
        #[cfg(unix)]
        {
            use std::os::unix::process::CommandExt;
            cmd.process_group(0);
        }
        #[cfg(windows)]
        {
            use std::os::windows::process::CommandExt;
            const CREATE_NEW_PROCESS_GROUP: u32 = 0x200;
            cmd.creation_flags(CREATE_NEW_PROCESS_GROUP);
        }
        Ok(Group {
            child: cmd.spawn()?,
        })
    }

    pub fn id(&self) -> u32 {
        self.child.id()
    }

    /// How the process ended, or `None` while it runs. The process is not
    /// reaped: as long as it is not, its id cannot be given to another one,
    /// and signalling its group is safe.
    #[cfg(unix)]
    pub fn ended(&mut self) -> Option<Exit> {
        use rustix::process::{WaitId, WaitIdOptions, waitid};
        let pid = rustix::process::Pid::from_child(&self.child);
        let how = WaitIdOptions::EXITED | WaitIdOptions::NOHANG | WaitIdOptions::NOWAIT;
        match waitid(WaitId::Pid(pid), how) {
            Ok(None) | Err(rustix::io::Errno::INTR) => None,
            Err(e) => Some(Err(e.to_string())),
            // Darwin gives all 32 bits here, where a shell and every other
            // way to wait see the low eight.
            Ok(Some(st)) => Some(
                match (st.exit_status().map(|n| n & 0xff), st.terminating_signal()) {
                    (Some(0), _) => Ok(()),
                    (Some(n), _) => Err(format!("exit status {n}")),
                    (_, Some(s)) => {
                        let core = if st.dumped() { " (core dumped)" } else { "" };
                        Err(format!("signal: {}{core}", signal_name(s)))
                    }
                    _ => return None,
                },
            ),
        }
    }

    #[cfg(windows)]
    pub fn ended(&mut self) -> Option<Exit> {
        match self.child.try_wait() {
            Ok(None) => None,
            Err(e) => Some(Err(e.to_string())),
            Ok(Some(st)) if st.success() => Some(Ok(())),
            Ok(Some(st)) => Some(Err(format!("exit status {}", st.code().unwrap_or(-1)))),
        }
    }

    /// Asks the whole group to stop, or forces it.
    #[cfg(unix)]
    fn signal(&self, force: bool) {
        use rustix::process::{Pid, Signal, kill_process_group};
        let sig = if force { Signal::KILL } else { Signal::TERM };
        // Fails only when nothing is left to stop.
        let _ = kill_process_group(Pid::from_child(&self.child), sig);
    }

    /// Windows has no polite signal for console programs.
    #[cfg(windows)]
    fn signal(&self, _force: bool) {
        let taskkill = std::env::var_os("SystemRoot")
            .map(|r| PathBuf::from(r).join("System32").join("taskkill.exe"))
            .unwrap_or_else(|| "taskkill".into());
        let _ = Command::new(taskkill)
            .args(["/T", "/F", "/PID", &self.id().to_string()])
            .output();
    }

    /// Stops the group: politely, and after two seconds by force. `done`
    /// says whether everything worth waiting for has ended.
    pub fn stop(&mut self, mut done: impl FnMut(&mut Group) -> bool) {
        self.signal(false);
        if !wait_until(GRACE, || done(self)) {
            self.force();
            // Something that left the group cannot be waited for.
            wait_until(Duration::from_secs(1), || done(self));
        } else {
            self.force();
        }
    }

    /// Kills the leader before its group, so a shell cannot report its
    /// children being killed on the way out.
    fn force(&mut self) {
        #[cfg(unix)]
        {
            let _ = self.child.kill();
        }
        self.signal(true);
    }

    /// Collects the ended process. Call it last.
    pub fn reap(&mut self) {
        let _ = self.child.try_wait();
    }
}

const GRACE: Duration = Duration::from_secs(2);

/// Waits for `done`, at most for `limit`; says whether it happened.
fn wait_until(limit: Duration, mut done: impl FnMut() -> bool) -> bool {
    let end = Instant::now() + limit;
    loop {
        if done() {
            return true;
        }
        if Instant::now() >= end {
            return false;
        }
        std::thread::sleep(Duration::from_millis(5));
    }
}

#[cfg(unix)]
fn signal_name(n: i32) -> String {
    use rustix::process::Signal;
    let name = match Signal::from_named_raw(n) {
        Some(Signal::HUP) => "hangup",
        Some(Signal::INT) => "interrupt",
        Some(Signal::QUIT) => "quit",
        Some(Signal::ILL) => "illegal instruction",
        Some(Signal::TRAP) => "trace/breakpoint trap",
        Some(Signal::ABORT) => "aborted",
        Some(Signal::BUS) => "bus error",
        Some(Signal::FPE) => "floating point exception",
        Some(Signal::KILL) => "killed",
        Some(Signal::USR1) => "user defined signal 1",
        Some(Signal::SEGV) => "segmentation fault",
        Some(Signal::USR2) => "user defined signal 2",
        Some(Signal::PIPE) => "broken pipe",
        Some(Signal::ALARM) => "alarm clock",
        Some(Signal::TERM) => "terminated",
        _ => return format!("signal {n}"),
    };
    name.into()
}
