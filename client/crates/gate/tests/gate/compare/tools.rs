use serde_json::{Value, json};

use super::Stricter::*;
use super::go::Random;
use super::{Answer, Pair, Stricter, random};

const STARTS: [&str; 12] = [
    "",
    "",
    "",
    "./",
    "~/",
    "~/ws/",
    "BASE/1/2/3/4/home/",
    "BASE/1/2/3/4/home/ws/",
    "../",
    "~\\",
    "/proc/self/root/BASE/1/2/3/4/home/",
    "//BASE/1/2/3/4/home/ws//",
];
const NAMES: [&str; 52] = [
    "..",
    "..",
    "..",
    ".",
    "",
    "a.txt",
    "a.txt",
    "src",
    "src",
    "deep",
    "top",
    "top",
    "x.txt",
    "main.rs",
    "deny.txt",
    "secrets",
    "sub",
    "key",
    "new",
    "new dir",
    "sp ace",
    "ü 文.txt",
    "新",
    "up",
    "out",
    "keys",
    "abs",
    "abskey",
    "srcl",
    "filel",
    "loop",
    "gone",
    "gonedir",
    "rc",
    "ak",
    "addl",
    "back",
    "in",
    "ws",
    "outside",
    "f.txt",
    "add",
    "private",
    "note",
    ".ssh",
    "id_rsa",
    ".SSH",
    "Secrets",
    ".aws",
    ".config",
    "sub2agent",
    ".git",
];

fn path(r: &mut Random) -> String {
    let start = r.pick(&STARTS);
    let n = 1 + r.below(4);
    let names: Vec<&str> = (0..n).map(|_| r.pick(&NAMES)).collect();
    let end = ["", "", "", "", "/", " "][r.below(6)];
    format!("{start}{}{end}", names.join("/"))
}

#[test]
fn reads_and_writes_are_decided_as_in_go() {
    let Some(mut p) = Pair::new("deny", "claude") else {
        return;
    };
    let mut r = random(1);
    for i in 0..4000 {
        let at = path(&mut r);
        match i % 8 {
            0..=2 => p.same("Read", json!({"file_path": at})),
            3 => p.same("list_dir", json!({"path": at})),
            4 | 5 => p.same(
                "Write",
                json!({"file_path": at, "content": format!("new {i}\n")}),
            ),
            6 => p.same(
                "Edit",
                json!({"file_path": at, "old_string": "", "new_string": "made"}),
            ),
            _ => {
                let op = r.pick(&["Add", "Delete", "Update"]);
                let patch = format!(
                    "*** Begin Patch\n*** {op} File: {at}\n@@\n-one\n+uno\n*** End Patch\n"
                );
                p.same("apply_patch", json!({"input": patch}));
            }
        }
    }
    p.finish(&[LetterCase, Arguments, DeletedWorkspace]);
}

/// Chains of links only, which meet rarely in the test above.
#[test]
fn links_are_followed_as_the_system_does() {
    let Some(mut p) = Pair::new("allow", "claude") else {
        return;
    };
    let mut r = random(2);
    const FOLDERS: [&str; 11] = [
        "",
        "src/deep/top/",
        "src/deep/top/",
        "srcl/",
        "srcl/deep/top/",
        "addl/",
        "addl/back/",
        "out/",
        "out/in/",
        "up/ws/",
        "gone/",
    ];
    const ENDS: [&str; 8] = [
        "rc",
        "ak",
        "gone",
        "abs",
        "filel",
        "new",
        "in",
        "src/deep/top",
    ];
    for i in 0..1500 {
        let at = r.text(&FOLDERS, 3) + r.pick(&ENDS);
        match i % 4 {
            0 => p.same("Read", json!({"file_path": at})),
            1 => p.same(
                "apply_patch",
                json!({"input": format!("*** Delete File: {at}\n")}),
            ),
            _ => p.same("Write", json!({"file_path": at, "content": "x"})),
        }
    }
    p.finish(&[DeletedWorkspace]);
}

/// Every case where this gate refuses and Go did not, by kind.
#[test]
fn stricter_than_go_only_where_listed() {
    let Some(mut p) = Pair::new("deny", "claude") else {
        return;
    };
    let patch = |s: &str| json!({"input": format!("*** Begin Patch\n{s}\n*** End Patch")});
    let write = |f: &str| json!({"file_path": f, "content": "x"});
    let cases: Vec<(Stricter, &str, Value)> = vec![
        (LetterCase, "Write", write("Secrets/new")),
        (Arguments, "Read", json!({})),
        (Arguments, "Read", json!({"file_path": ["a.txt"]})),
        (Arguments, "Read", json!(["a.txt"])),
        (Arguments, "Write", json!({"file_path": "a.txt"})),
        (
            Arguments,
            "Write",
            json!({"file_path": "a.txt", "content": {"a": 1}}),
        ),
        (
            Arguments,
            "Edit",
            json!({"file_path": "a.txt", "old_string": "one"}),
        ),
        (Arguments, "Glob", json!({"pattern": "*.txt", "path": 5})),
        (Arguments, "BashOutput", json!({"job_id": 5})),
    ];
    // Where the file system ignores case, as on macOS, Go refuses it too.
    let ignores_case = p.tree.ws.join("SECRETS").exists();
    for (why, tool, args) in cases {
        p.seen.clear();
        p.same(tool, args.clone());
        if ignores_case && why == LetterCase {
            assert!(p.seen.is_empty(), "{tool} {args}");
            continue;
        }
        assert_eq!(p.seen.keys().collect::<Vec<_>>(), [&why], "{tool} {args}");
    }
    for t in [&p.go_tree, &p.tree] {
        std::fs::remove_dir_all(&t.ws).unwrap();
        std::fs::create_dir(&t.ws).unwrap();
    }
    p.seen.clear();
    p.same("apply_patch", patch("*** Delete File: ."));
    assert_eq!(p.seen.keys().collect::<Vec<_>>(), [&DeletedWorkspace]);

    // Without a home the credential stores are unknown: neither reads.
    let policy = sub_gate::Policy {
        shell: sub_gate::Shell::Deny,
        deny_paths: vec![],
        add_dirs: vec![],
    };
    let gate = sub_gate::Gate::new(&p.tree.ws, None, policy).unwrap();
    assert!(gate.check_read("a.txt").is_err());
    let request = json!({"op": "runtime", "root": p.go_tree.ws, "home": "", "agent": "claude",
        "shell": "deny"});
    p.go.ask(&request);
    let (go, _) = p.ask("Read", &json!({"file_path": "a.txt"}), 0);
    assert!(go.denied(), "{go:?}");
}

#[test]
fn files_are_read_and_changed_as_in_go() {
    let Some(mut p) = Pair::new("deny", "claude") else {
        return;
    };
    let mut r = random(3);
    const FILES: [&str; 13] = [
        "a.txt",
        "no-newline",
        "crlf.txt",
        "empty",
        "newlines",
        "big.txt",
        "wide.txt",
        "bin.dat",
        "latin.txt",
        "pic.PNG",
        "sp ace/ü 文.txt",
        "src/main.rs",
        "filel",
    ];
    for f in FILES {
        for offset in [-1, 0, 1, 2, 3, 4, 5, 1999, 2999, 3000, 3001, 1i64 << 40] {
            for limit in [-1, 0, 1, 2, 2000, 5000] {
                let args = json!({"file_path": f, "offset": offset, "limit": limit});
                p.same("Read", args);
            }
        }
    }
    for odd in [json!(2.9), json!("2"), json!(null), json!(true)] {
        p.same(
            "Read",
            json!({"file_path": "a.txt", "offset": odd, "limit": odd}),
        );
        p.same("Read", json!({"file_path": "a.txt", "unknown": odd}));
    }
    const TEXT: [&str; 14] = [
        "one", "two", "\n", "\n", "o", "", "three", " ", "ü", "\r\n", "caf", "line 12", "\0", "文",
    ];
    for i in 0..800 {
        let file = r.pick(&FILES);
        if i % 50 == 0 {
            p.go_tree.reset();
            p.tree.reset();
        }
        p.same(
            "Edit",
            json!({"file_path": file, "old_string": r.text(&TEXT, 2),
                "new_string": r.text(&TEXT, 3), "replace_all": r.below(2) == 0}),
        );
    }
    const PATCH: [&str; 26] = [
        "*** Begin Patch\n",
        "*** Update File: a.txt\n",
        "*** Update File: a.txt\n",
        "*** Update File: crlf.txt\r\n",
        "*** Update File: src/main.rs\n",
        "*** Add File: new/f\n",
        "*** Delete File: a.txt\n",
        "*** Delete File: src\n",
        "*** Delete File: not-there\n",
        "*** Move to: b.txt\n",
        "*** Move to: ../b.txt\n",
        "*** End of File\n",
        "*** End Patch\n",
        "@@\n",
        "@@ fn main\n",
        " one\n",
        " two\n",
        "-two\n",
        "-one\n",
        "+uno\n",
        "+ü\n",
        "-three\n",
        "+\n",
        "\n",
        "-fn main() { one(); }\n",
        "no prefix\n",
    ];
    for i in 0..1500 {
        if i % 20 == 0 {
            p.go_tree.reset();
            p.tree.reset();
        }
        p.same("apply_patch", json!({"input": r.text(&PATCH, 9)}));
    }
    for (tool, args) in [
        ("apply_patch", json!({"input": ""})),
        ("apply_patch", json!({})),
        ("Nothing", json!({})),
        ("read_file", json!({"file_path": "a.txt"})),
        (
            "Edit",
            json!({"file_path": "a.txt", "old_string": "x", "new_string": "x"}),
        ),
        ("Bash", json!({"command": "echo"})),
        ("exec_command", json!({"cmd": "echo"})),
        ("PowerShell", json!({})),
    ] {
        p.same(tool, args);
    }
    p.finish(&[]);
}

#[test]
fn searches_find_the_same_as_in_go() {
    let Some(mut p) = Pair::new("deny", "codex") else {
        return;
    };
    let mut r = random(4);
    const BASES: [&str; 22] = [
        "",
        "",
        "",
        ".",
        "~",
        "~/.config",
        "..",
        "src",
        "srcl",
        "src/deep/top",
        "a.txt",
        "bin.dat",
        "latin.txt",
        "up",
        "out",
        "keys",
        "secrets",
        "sp ace",
        ".git",
        "node_modules",
        "not-there",
        "a.txt/x",
    ];
    const GLOB: [&str; 18] = [
        "*", "*", "**/", "?", "[a-z]", "[^a]", "{a,b}", "src/", ".txt", "a", "ü", "\\", "[",
        "main", ".rs", "deep/", "[a-", "key",
    ];
    for _ in 0..1200 {
        let (base, pattern) = (r.pick(&BASES), r.text(&GLOB, 3));
        p.same_search("Glob", &json!({"pattern": pattern, "path": base}));
    }
    p.same_search("Glob", &json!({}));

    const PATTERN: [&str; 17] = [
        "one", "one", "t", "wo", "^", "$", ".", "KEY", "\\w+", "(", "[", "ü", "|", "文", "\\", "-",
        "\\x00",
    ];
    const FILTER: [&str; 8] = ["", "", "", "*.txt", "!*.txt", "**", "[", "src/**"];
    // What both cut is not the same when ripgrep reports in another order.
    for t in [&p.go_tree, &p.tree] {
        std::fs::remove_file(t.ws.join("big.txt")).unwrap();
        std::fs::remove_file(t.ws.join("wide.txt")).unwrap();
    }
    for i in 0..500 {
        let (base, mut filter) = (r.pick(&BASES[..20]), r.pick(&FILTER));
        if filter == "src/**" && ["srcl", "src/deep/top", "up", "out"].contains(&base) {
            // A filter with a folder counts from the workspace. Go names the
            // files by the link, this side by their real place.
            filter = "";
        }
        if base == "bin.dat" {
            // Ripgrep itself answers `.$` on binary data differently for a
            // name (Go) and an open file (here). The plain cases are below.
            continue;
        }
        let args = json!({"pattern": r.text(&PATTERN, 2), "path": base, "glob": filter});
        p.same_search(["Grep", "grep_files"][i % 2], &args);
    }
    for base in &BASES[20..] {
        p.same("Grep", json!({"pattern": "one", "path": base}));
    }
    p.same("Grep", json!({}));
    p.go_tree.reset();
    p.tree.reset();
    for file in ["big.txt", "wide.txt", "pic.PNG", "empty", "bin.dat"] {
        for pattern in ["one", "y+", "ü", "PNG", "zzz"] {
            p.same("Grep", json!({"pattern": pattern, "path": file}));
        }
    }
    p.finish(&[]);
}

#[test]
fn commands_run_as_in_go() {
    let Some(mut p) = Pair::new("allow", "claude") else {
        return;
    };
    let mut r = random(5);
    const PARTS: [&str; 34] = [
        "echo ",
        "echo ",
        "echo ",
        "printf '%s\\n' ",
        "'",
        "\"",
        "\\",
        "$x",
        "${x}",
        "x='a  b'",
        ";",
        "; ",
        " && ",
        " || ",
        " | cat",
        " | wc -c",
        "\n",
        "#",
        "$(echo hi)",
        "`echo hi`",
        "(",
        ")",
        "ü 文",
        "*.txt",
        "?",
        "~",
        " >&2 ",
        "cd src; ",
        "cd ..; ",
        "false",
        "exit 3",
        "cat a.txt",
        "\t",
        "!",
    ];
    for _ in 0..500 {
        // Leaving the tree would compare the rest of the machine.
        p.same(
            "Bash",
            json!({"command": r.text(&PARTS, 7), "workdir": "~/ws"}),
        );
    }
    for command in [
        "cd src && pwd | tail -c 8",
        "pwd | tail -c 8; basename \"$PWD\"",
        "cd deep; exit 4",
        "basename \"$PWD\"",
        "cd ../..",
        "cd 'sp ace' && ls",
        "cd /; false",
        "pwd",
        "exec 1>&-; echo x",
        "seq 1 20000",
        "printf 'ü%.0s' {1..20000}",
        "printf 'x%.0s' {1..30000}",
        "printf 'x%.0s' {1..30001}; printf '\\n\\n\\n'",
        "printf '\\n\\n a \\n\\n'",
        "printf '\\xff\\xfe a\\0b'",
        "echo out; echo err >&2; exit 7",
        "kill -9 $$",
        "echo a; kill -TERM $$",
        "(exit 1)",
        "trap 'echo bye' EXIT",
        "cat",
        "not-a-command",
        "if",
        "echo \"open",
        "read x; echo \"[$x]\"",
        "echo $0 $# $SHLVL",
    ] {
        p.same("Bash", json!({"command": command}));
    }
    for args in [
        json!({"command": "pwd", "workdir": "src"}),
        json!({"command": "pwd", "workdir": "not-there"}),
        json!({"command": "pwd", "workdir": "a.txt"}),
        json!({"cmd": "echo cmd"}),
        json!({"command": "", "cmd": "echo cmd"}),
        json!({"command": ""}),
        json!({"command": "echo a; sleep 20", "timeout": 1000}),
        json!({"command": "echo a; sleep 20", "timeout_ms": 5}),
        json!({"command": "echo fast", "timeout": -1}),
        json!({"command": "sleep 20", "timeout": 1500}),
    ] {
        p.same("Bash", args);
    }
    for command in ["echo a; sleep 20", "trap '' TERM; echo a; sleep 20"] {
        let (go, rust) = p.ask("Bash", &json!({"command": command}), 300);
        assert_eq!(go, rust, "cancelled: {command}");
        assert!(rust.error);
    }
    p.finish(&[Arguments]);
}

/// Without the process number and the name of the log.
fn started(a: &Answer) -> String {
    let t = a.text();
    let (start, rest) = t.split_once("pid=").unwrap();
    let log = rest.split_once("log=").unwrap().1;
    let (log, end) = log.split_once("). ").unwrap();
    assert!(log.ends_with(".log"), "{t}");
    format!("{start}{end}")
}

#[test]
fn background_jobs_are_reported_as_in_go() {
    let Some(mut p) = Pair::new("allow", "claude") else {
        return;
    };
    for (i, command) in [
        "echo a; echo b >&2",
        "exit 3",
        "printf '\\n\\xff ü'",
        "seq 1 20000",
        "kill -9 $$",
        "basename \"$PWD\"; cat",
    ]
    .iter()
    .enumerate()
    {
        let args = json!({"command": command, "run_in_background": true, "workdir": "src"});
        let (go, rust) = p.ask("Bash", &args, 0);
        assert_eq!(started(&go), started(&rust));
        let id = json!({"job_id": format!("bg-{}", i + 1)});
        let end = std::time::Instant::now() + std::time::Duration::from_secs(10);
        loop {
            let (go, rust) = p.ask("BashOutput", &id, 0);
            if ![&go, &rust]
                .iter()
                .any(|a| a.text().starts_with("[running]"))
            {
                assert_eq!(go, rust, "{command}");
                break;
            }
            assert!(std::time::Instant::now() < end, "{command} does not end");
            std::thread::sleep(std::time::Duration::from_millis(20));
        }
        // Go leaves its log, so this side does too; the test tidies up.
        for a in [&go, &rust] {
            let log = a.text().split_once("log=").unwrap().1;
            std::fs::remove_file(log.split_once("). ").unwrap().0).unwrap();
        }
    }
    p.same("BashOutput", json!({"job_id": "bg-99"}));
    p.same("BashOutput", json!({}));
    p.go.ask(&json!({"op": "kill"}));
}
