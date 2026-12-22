//! Commands: stopping them, and what they leave behind.

use std::path::Path;
use std::time::{Duration, Instant};

use serde_json::json;
use sub_gate::*;

use crate::support::*;

fn wait_for(what: &str, mut f: impl FnMut() -> bool) {
    let end = Instant::now() + Duration::from_secs(5);
    while !f() {
        assert!(Instant::now() < end, "{what} did not happen");
        std::thread::sleep(Duration::from_millis(10));
    }
}

fn pid(file: &Path) -> String {
    let mut pid = String::new();
    wait_for("the process", || {
        pid = std::fs::read_to_string(file)
            .unwrap_or_default()
            .trim()
            .into();
        !pid.is_empty()
    });
    pid
}

fn alive(pid: &str) -> bool {
    let out = std::process::Command::new("ps")
        .args(["-o", "stat=", "-p", pid])
        .output()
        .unwrap();
    let stat = String::from_utf8(out.stdout).unwrap();
    !stat.trim().is_empty() && !stat.starts_with('Z')
}

/// The call waited for whoever held the output, so `setsid` made the time
/// limit useless.
#[cfg(target_os = "linux")]
#[test]
fn timeout_holds_for_a_process_that_left_the_group() {
    let home = Home::new(&[]);
    let rt = home.runtime(Shell::Allow);
    let start = Instant::now();
    let out = run(
        &rt,
        "Bash",
        json!({"command": "setsid sleep 9 & echo hi", "timeout": 1000}),
    )
    .unwrap_err();
    assert_eq!(out, "hi\n[command timed out after 1s]");
    assert!(
        start.elapsed() < Duration::from_secs(6),
        "{:?}",
        start.elapsed()
    );
}

#[test]
fn timeout_stops_everything_the_command_started() {
    let home = Home::new(&[]);
    let rt = home.runtime(Shell::Allow);
    let cmd =
        "trap '' TERM; (trap '' TERM; sh -c 'echo $PPID' > pid; sleep 30; sleep 30) & wait; wait";
    let out = run(&rt, "Bash", json!({"command": cmd, "timeout": 1000})).unwrap_err();
    assert!(out.ends_with("[command timed out after 1s]"), "{out}");
    let pid = pid(&home.ws.join("pid"));
    wait_for("the end of the child", || !alive(&pid));
}

#[test]
fn cancel_stops_the_command() {
    let home = Home::new(&[]);
    let rt = home.runtime(Shell::Allow);
    let cancel = Cancel::default();
    std::thread::scope(|s| {
        let start = Instant::now();
        let t = s.spawn(|| {
            let c = call(
                "Bash",
                json!({"command": "echo $$ > pid; echo before; sleep 30"}),
            );
            rt.execute(&c, &cancel)
        });
        let pid = pid(&home.ws.join("pid"));
        cancel.cancel();
        let r = t.join().unwrap();
        assert!(r.is_error, "{r:?}");
        assert!(
            r.content[0]["text"].as_str().unwrap().starts_with("before"),
            "{r:?}"
        );
        assert!(start.elapsed() < Duration::from_secs(5));
        wait_for("the end of the command", || !alive(&pid));
    });
}

/// Force was only used two seconds later by a timer that ended with the
/// program, so a job ignoring the polite signal outlived the client.
#[test]
fn background_jobs_end_with_the_runtime() {
    let home = Home::new(&[]);
    let rt = home.runtime(Shell::Allow);
    let cmd = "trap '' TERM; echo $$ > pid; echo started; while :; do sleep 1; done";
    let out = run(
        &rt,
        "Bash",
        json!({"command": cmd, "run_in_background": true}),
    )
    .unwrap();
    assert!(
        out.starts_with("Background job started: bg-1 (pid="),
        "{out}"
    );
    let log = out
        .split_once("log=")
        .unwrap()
        .1
        .split_once(')')
        .unwrap()
        .0
        .to_string();
    let pid = pid(&home.ws.join("pid"));
    wait_for("the output", || {
        run(&rt, "BashOutput", json!({"job_id": "bg-1"})).unwrap() == "[running]\nstarted\n"
    });
    drop(rt);
    assert!(!alive(&pid));
    std::fs::remove_file(log).unwrap();
}

/// Output that never ends must not be kept in memory.
#[test]
fn endless_output_is_cut_and_stopped() {
    let home = Home::new(&[]);
    let rt = home.runtime(Shell::Allow);
    let out = run(&rt, "Bash", json!({"command": "yes", "timeout": 1000})).unwrap_err();
    assert!(out.len() < MAX_OUTPUT_CHARS + 200, "{}", out.len());
    assert!(out.contains("bytes omitted") && out.ends_with("[command timed out after 1s]"));
}

/// The folder a command ends in is where the next one starts.
#[test]
fn folder_of_the_last_command_is_kept() {
    let home = Home::new(&[("proj/sub dir/x", "")]);
    let rt = home.runtime(Shell::Allow);
    let sh = |c: &str| run(&rt, "Bash", json!({"command": c})).unwrap();
    sh("cd 'sub dir'; exit 0");
    assert_eq!(
        sh("ls; pwd"),
        format!("x\n{}", home.ws.join("sub dir").display())
    );
    let c = json!({"cmd": "cd /; pwd", "workdir": "."});
    assert_eq!(run(&rt, "exec_command", c).unwrap(), "/");
    assert_eq!(sh("ls"), "x");
}

/// A command that removed its own folder left every later one without a
/// place to start. So did text that the bash of macOS put before the folder.
#[test]
fn folder_that_is_gone_is_not_kept() {
    let home = Home::new(&[("proj/x", "")]);
    let rt = home.runtime(Shell::Allow);
    let sh = |c: &str| run(&rt, "Bash", json!({"command": c}));
    let _ = sh("mkdir gone; cd gone; rmdir ../gone");
    assert_eq!(sh("ls").unwrap(), "x");
    let _ = sh("exec 1>&-; echo x");
    assert_eq!(sh("ls").unwrap(), "x");
    // The same on every system.
    let _ = sh("pwd() { printf 'x\\n/\\n'; }");
    assert_eq!(sh("ls").unwrap(), "x");
}

/// Bash starts its messages with the name it was called by, and that was the
/// full path.
#[test]
fn errors_of_bash_name_it_without_its_folder() {
    let home = Home::new(&[]);
    let rt = home.runtime(Shell::Allow);
    let out = run(&rt, "Bash", json!({"command": "no-such-program"})).unwrap_err();
    let want =
        |line| format!("bash: line {line}: no-such-program: command not found\n[exit status 127]");
    // The bash 3.2 of macOS counts the lines of `-c` from zero.
    let old = cfg!(target_os = "macos") && out == want(2);
    assert!(old || out == want(3), "{out}");
}

/// macOS said "exit status 258" where the shell itself says 2.
#[cfg(unix)]
#[test]
fn exit_status_has_eight_bits() {
    let home = Home::new(&[]);
    let rt = home.runtime(Shell::Allow);
    let sh = |c: &str| run(&rt, "Bash", json!({"command": c}));
    let out = sh("exec perl -e 'exit 258'").unwrap_err();
    assert_eq!(out, "exit status 2");
    assert_eq!(sh("exec perl -e 'exit 256'").unwrap(), "(no output)");
}
