//! Ways to reach credentials, denied files or places outside the workspace.
//! The Go gate let most of these through; each is named after what happened.

use serde_json::json;
use sub_gate::*;

use crate::support::*;

const KEY: &str = "PRIVATE-KEY-DO-NOT-LEAK";

fn deny(paths: &[&str]) -> Policy {
    Policy {
        deny_paths: paths.iter().map(|p| p.to_string()).collect(),
        ..policy(Shell::Deny)
    }
}

/// Only the folder a search started in was checked, so a search from the
/// home directory printed the access token and the user's keys.
#[test]
fn search_above_a_denied_folder_does_not_show_it() {
    let home = Home::new(&[
        (".ssh/id_rsa", KEY),
        (".config/sub2agent/config.toml", KEY),
        (".config/other/notes", "PRIVATE-but-fine"),
        ("proj/secrets/prod.env", KEY),
        ("proj/.env", KEY),
    ]);
    let rt = home.with(deny(&["secrets", "~/proj/.env"]));
    for args in [
        json!({"pattern": "PRIVATE"}),
        json!({"pattern": "PRIVATE", "glob": ".env"}),
        json!({"pattern": "PRIVATE", "path": "~"}),
        json!({"pattern": "PRIVATE", "path": "~", "glob": "**"}),
        json!({"pattern": "PRIVATE", "path": "~/.config"}),
    ] {
        let (Ok(out) | Err(out)) = run(&rt, "Grep", args.clone());
        assert!(!out.contains(KEY), "{args}: {out}");
    }
    // This names another folder in ripgrep's process: the workspace.
    let (Ok(out) | Err(out)) = run(
        &rt,
        "Grep",
        json!({"pattern": "PRIVATE", "path": "/proc/self/cwd"}),
    );
    assert!(!out.contains("prod.env:1:"), "{out}");
    let out = run(
        &rt,
        "Grep",
        json!({"pattern": "PRIVATE", "path": "~/.config"}),
    )
    .unwrap();
    assert!(out.ends_with("other/notes:1:PRIVATE-but-fine"), "{out}");
    for args in [
        json!({"pattern": "*", "path": "~"}),
        json!({"pattern": "id_*", "path": "~"}),
        json!({"pattern": "**/*"}),
    ] {
        let out = run(&rt, "Glob", args).unwrap();
        for name in ["id_rsa", "config.toml", "prod.env", ".env"] {
            assert!(!out.contains(name), "{out}");
        }
    }
}

/// A link's target was joined to the path as written, not to the folder the
/// link is really in, so links in a repository alone led to `~/.bashrc`.
#[test]
fn link_seen_through_a_folder_link_cannot_lead_outside() {
    let home = Home::new(&[("proj/a/b/x", ""), (".ssh/known_hosts", "")]);
    home.link("proj/a/b/dir", "../..");
    home.link("proj/rc", "../.bashrc");
    home.link("proj/k", "../.ssh/authorized_keys");
    home.link("proj/have", "../.ssh/known_hosts");
    let rt = home.runtime(Shell::Deny);
    for p in ["rc", "k", "have"] {
        for p in [p.to_string(), format!("a/b/dir/{p}")] {
            let why = write(&rt, &p, "evil").unwrap_err();
            assert!(why.starts_with("denied by local policy"), "{p}: {why}");
            let patch = format!("*** Begin Patch\n*** Add File: {p}\n+evil\n*** End Patch");
            run(&rt, "apply_patch", json!({"input": patch})).unwrap_err();
        }
    }
    assert!(!home.path.join(".bashrc").exists());
    assert!(!home.path.join(".ssh/authorized_keys").exists());
    assert_eq!(
        std::fs::read(home.path.join(".ssh/known_hosts")).unwrap(),
        b""
    );
}

/// With `HOME` unset the credential stores were not protected at all.
#[test]
fn without_a_home_nothing_is_read() {
    let home = Home::new(&[(".ssh/id_rsa", KEY), ("proj/a", KEY)]);
    for h in [None, Some(std::path::Path::new("relative"))] {
        let rt = Runtime::new(&home.ws, h, "claude", "", policy(Shell::Deny)).unwrap();
        for p in [home.path.join(".ssh/id_rsa"), home.ws.join("a")] {
            let why = read(&rt, p).unwrap_err();
            assert!(why.contains("home directory is unknown"), "{why}");
        }
        run(
            &rt,
            "Grep",
            json!({"pattern": "PRIVATE", "path": home.path}),
        )
        .unwrap_err();
        write(&rt, "b", "").unwrap_err();
    }
}

/// On disks that ignore letter case `~/.SSH` is `~/.ssh`.
#[test]
fn other_letter_case_does_not_open_a_credential_store() {
    let home = Home::new(&[(".SSH/id_rsa", KEY), (".Config/Sub2Agent/config.toml", KEY)]);
    let rt = home.runtime(Shell::Deny);
    read(&rt, "~/.SSH/id_rsa").unwrap_err();
    read(&rt, "~/.Config/Sub2Agent/config.toml").unwrap_err();
    assert!(sensitive_path(&home.path, &home.path.join(".Ssh/id")));
}

/// Another name for the same folder or file does not help: what counts is
/// the object on the disk.
#[test]
fn other_names_of_a_denied_file_are_denied() {
    let home = Home::new(&[("proj/prod.env", KEY), ("vault/key", KEY)]);
    std::fs::hard_link(home.ws.join("prod.env"), home.ws.join("copy")).unwrap();
    home.link(".aws", home.path.join("vault"));
    let rt = home.with(deny(&["prod.env"]));
    for p in [
        "prod.env",
        "copy",
        "~/vault/key",
        "~/.aws/key",
        "/proc/self/root/../proc/self/cwd/../vault",
    ] {
        let r = read(&rt, p);
        assert!(!format!("{r:?}").contains(KEY), "{p}: {r:?}");
    }
    let (Ok(out) | Err(out)) = run(&rt, "Grep", json!({"pattern": "PRIVATE", "path": "~"}));
    assert_eq!(out, "(no matches)");
}

#[test]
fn environment_of_processes_is_not_read() {
    let home = Home::new(&[]);
    home.link("proj/me", "/proc/self");
    let rt = home.runtime(Shell::Allow);
    let pid = std::process::id();
    for p in [
        "/proc/self/environ".to_string(),
        "me/environ".into(),
        format!("/proc/{pid}/task/{pid}/environ"),
        "/proc/self/root/proc/self/environ".into(),
    ] {
        let r = read(&rt, &p);
        assert!(r.is_err(), "{p}: {r:?}");
    }
    let (Ok(out) | Err(out)) = run(
        &rt,
        "Grep",
        json!({"pattern": "PATH=", "path": "/proc/self/environ"}),
    );
    assert!(!out.contains("PATH="), "{out}");
}

/// Git runs the programs its own files name, so with the shell off a write
/// to `.git/config` was a way to run commands.
#[test]
fn git_files_are_not_written_with_the_shell_off() {
    let home = Home::new(&[("proj/.git/config", ""), ("proj/.gitignore", "")]);
    home.link("proj/g", ".git");
    let rt = home.runtime(Shell::Deny);
    for p in [
        ".git/config",
        ".git/hooks/pre-commit",
        "sub/.git/config",
        "g/config",
        ".GIT/config",
        ".git",
    ] {
        let why = write(&rt, p, "[core]\nfsmonitor = evil\n").unwrap_err();
        assert!(why.contains("git directory"), "{p}: {why}");
    }
    write(&rt, ".gitignore", "target\n").unwrap();
    // With the shell on this would only get in the way.
    write(&home.runtime(Shell::Allow), ".git/config", "").unwrap();
}

/// What a repository's git settings name is not run by the client itself.
#[test]
fn sync_does_not_run_programs_named_by_the_repository() {
    let home = Home::new(&[("proj/a", "")]);
    let git = |args: &[&str]| {
        let out = std::process::Command::new("git")
            .args(args)
            .current_dir(&home.ws)
            .output()
            .unwrap();
        assert!(out.status.success(), "{out:?}");
    };
    git(&["init", "-q"]);
    git(&["config", "core.fsmonitor", "touch ran; false"]);
    let parts = ProjectSync {
        instructions: true,
        skills: true,
        safe_settings: true,
    };
    let b = collect_project_sync(home.runtime(Shell::Deny).gate(), "claude", parts).unwrap();
    assert!(b.git_status.contains("?? a"), "{b:?}");
    assert!(!home.ws.join("ran").exists(), "core.fsmonitor ran");
}

/// The user's own list of denied files did not hold for the start-up sync.
#[test]
fn sync_does_not_send_denied_files() {
    let home = Home::new(&[
        ("proj/CLAUDE.md", KEY),
        ("proj/.claude/rules/a.md", KEY),
        ("proj/.claude/skills/s/SKILL.md", KEY),
    ]);
    let rt = home.with(deny(&[
        "CLAUDE.md",
        ".claude/rules",
        ".claude/skills/s/SKILL.md",
    ]));
    let parts = ProjectSync {
        instructions: true,
        skills: true,
        safe_settings: true,
    };
    let b = collect_project_sync(rt.gate(), "claude", parts).unwrap();
    assert!(!serde_json::to_string(&b).unwrap().contains(KEY), "{b:?}");
}

/// The transcript's name was checked, but not where links take it.
#[test]
fn transcript_does_not_follow_links_out_of_the_session_folder() {
    let home = Home::new(&[(".bashrc", "")]);
    let sid = "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a";
    let m = TranscriptMirror::new(&home.path, &home.ws, "claude");
    let dst = m.native_path("claude", sid, "").unwrap();
    home.link(
        dst.strip_prefix(&home.path).unwrap().to_str().unwrap(),
        home.path.join(".bashrc"),
    );
    let p = TranscriptAppend {
        agent: "claude".into(),
        session_id: sid.into(),
        lines: vec!["evil".into()],
        ..Default::default()
    };
    let r = m.append(&p);
    assert!(matches!(r, Err(TranscriptError::Refused(_))), "{r:?}");
    assert_eq!(std::fs::read(home.path.join(".bashrc")).unwrap(), b"");

    // The whole folder may be a link: that is the user's own arrangement.
    let home = Home::new(&[("disk/x", "")]);
    home.link(".claude", home.path.join("disk"));
    TranscriptMirror::new(&home.path, &home.ws, "claude")
        .append(&p)
        .unwrap();
}

/// The test process has a disposable sign-in. No command started through
/// the local gate should inherit any of those values.
#[test]
fn shell_tools_never_inherit_sub2agent_credentials() {
    const CHILD: &str = "SUB2AGENT_TEST_SHELL_CREDENTIALS";
    if std::env::var_os(CHILD).is_none() {
        let status = std::process::Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "secrets::shell_tools_never_inherit_sub2agent_credentials",
            ])
            .env(CHILD, "1")
            .env("SUB2AGENT_TOKEN", "test-only-placeholder")
            .env("SUB2AGENT_HOST_CLOUD_SCOPE", "test-only-scope")
            .status()
            .unwrap();
        assert!(status.success());
        return;
    }
    let home = Home::new(&[]);
    let rt = home.runtime(Shell::Allow);
    let script = r#"if [ -n "$SUB2AGENT_TOKEN$SUB2AGENT_HOST_CLOUD_SCOPE" ]; then echo present; else echo cleared; fi"#;
    let output = run(&rt, "Bash", json!({"command":script})).unwrap();
    assert_eq!(output, "cleared");
}

/// `sub mcp serve` promises agents only the served folder, but the gate held
/// only writing to it: every other file of the user could be read.
#[test]
fn a_confined_runtime_reads_only_the_workspace() {
    let home = Home::new(&[
        ("proj/src/in.txt", "INSIDE"),
        ("notes/out.txt", "OUTSIDE-SECRET"),
        ("project-two/out.txt", "OUTSIDE-SECRET"),
    ]);
    home.link("proj/file-link", "../notes/out.txt");
    home.link("proj/dir-link", "../notes");
    let outside = home.path.join("notes/out.txt");
    // Without it the agent reads what the user can, as before.
    assert!(read(&home.runtime(Shell::Deny), &outside).is_ok());

    let rt = home.runtime(Shell::Deny).confined();
    assert!(read(&rt, "src/in.txt").unwrap().contains("INSIDE"));
    // Plain text, not a regular expression: without ripgrep the search is
    // literal, and both searches must be held to the folder.
    let found = run(&rt, "Grep", json!({"pattern": "SIDE"})).unwrap();
    assert!(
        found.contains("INSIDE") && !found.contains("SECRET"),
        "{found}"
    );
    assert!(
        run(&rt, "Glob", json!({"pattern": "**/*.txt"}))
            .unwrap()
            .contains("in.txt")
    );
    for path in [
        outside.to_str().unwrap(),
        "~/notes/out.txt",
        "../notes/out.txt",
        "../project-two/out.txt",
        "file-link",
        "dir-link/out.txt",
        "/proc/self/cwd/../notes/out.txt",
        "/etc/hostname",
    ] {
        let got = read(&rt, path);
        assert!(got.is_err(), "{path}: {got:?}");
    }
    for path in ["~", "..", "/", "dir-link", "../notes"] {
        for (tool, pattern) in [("Grep", "OUTSIDE"), ("Glob", "**/*.txt")] {
            let (Ok(out) | Err(out)) = run(&rt, tool, json!({"pattern": pattern, "path": path}));
            assert!(
                !out.contains("SECRET") && !out.contains("out.txt"),
                "{tool} {path}: {out}"
            );
        }
    }
    let (Ok(out) | Err(out)) = run(&rt, "Glob", json!({"pattern": "../notes/*"}));
    assert!(!out.contains("out.txt"), "{out}");
}
