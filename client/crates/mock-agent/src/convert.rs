//! `sub-mock-agent convert`: a local Claude Code or Codex transcript as a
//! scenario file, so that a real conversation can be replayed for free.
//!
//! The scenario holds the words, paths and command output of the transcript.
//! It is therefore written where git does not see it, readable by its owner
//! only, and nothing of it is printed. Transcripts are only ever read.

mod claude;
mod codex;

use std::collections::BTreeSet;
use std::ffi::OsString;
use std::fs::File;
use std::io::BufRead;
use std::io::BufReader;
use std::io::Write;
use std::path::Path;
use std::path::PathBuf;
use std::process::ExitCode;

use anyhow::Context;
use serde_json::Value;
use serde_json::json;

use crate::scenario::Scenario;
use crate::step::Step;

/// Where scenarios go unless `--out` says otherwise. The repository ignores
/// it, and it ignores itself in every other one.
const PRIVATE_DIR: &str = ".mock-scenarios";
/// Longest pause kept from the transcript.
const MAX_PAUSE_MS: i64 = 2_000;
/// Shorter pauses are left out.
const MIN_PAUSE_MS: i64 = 20;
const MAX_MATCH_CHARS: usize = 200;

const USAGE: &str = "\
Usage: sub-mock-agent convert <transcript.jsonl> [--out <path>] [--force]

Turns a local transcript into a scenario for `sub-mock-agent --scenario`:
  Claude Code  ~/.claude/projects/<project>/<session>.jsonl, with the subagents
               kept next to it
  Codex        ~/.codex/sessions/<year>/<month>/<day>/rollout-*.jsonl

The nth prompt plays the nth turn of the transcript, whatever you type.
Pauses are kept up to two seconds each; --speed plays them faster.

THE RESULT IS PRIVATE. It contains the prompts, answers, file contents, paths
and command output of the transcript. Do not commit or share it. The
transcript itself is only read, and nothing of it is printed or sent.

Options:
  --out <path>  Where to write the scenario. The default is
                .mock-scenarios/<transcript name>.json in the current directory,
                a folder that git ignores. With another path, keeping the file
                out of git is up to you
  --force       Replace an existing scenario
  -h, --help    Show this help
";

/// What a transcript says, before it is cut into turns.
#[derive(Default)]
struct Transcript {
    agent: &'static str,
    cwd: Option<String>,
    events: Vec<Timed>,
    /// Ids of the Claude Code tool calls so far, subagents included.
    calls: BTreeSet<String>,
    /// Every file that was read; none of them may be written to.
    sources: Vec<PathBuf>,
    subagents: usize,
    /// Lines that are not JSON, such as one still being written.
    unreadable: usize,
}

struct Timed {
    ms: i64,
    event: Event,
}

enum Event {
    /// The user's prompt, which starts a turn.
    Prompt(String),
    /// The user stopped the turn.
    Cancelled,
    Text(String),
    Thought(String),
    /// A raw ACP `session/update`.
    Update(Value),
}

impl Transcript {
    fn push(&mut self, ms: i64, event: Event) {
        self.events.push(Timed { ms, event });
    }
}

pub fn run(args: impl Iterator<Item = String>) -> anyhow::Result<ExitCode> {
    let mut source = None;
    let mut out = None;
    let mut force = false;
    let mut args = args;
    while let Some(arg) = args.next() {
        if arg == "-h" || arg == "--help" {
            print!("{USAGE}");
            return Ok(ExitCode::SUCCESS);
        } else if arg == "--force" {
            force = true;
        } else if arg == "--out" {
            out = Some(args.next().context("--out needs a path")?);
        } else if let Some(path) = arg.strip_prefix("--out=") {
            out = Some(path.to_string());
        } else if arg.starts_with('-') || source.is_some() {
            anyhow::bail!("unexpected argument `{arg}` (see `sub-mock-agent convert --help`)");
        } else {
            source = Some(PathBuf::from(arg));
        }
    }
    let source =
        source.context("convert needs a transcript (see `sub-mock-agent convert --help`)")?;
    let transcript =
        read(&source).with_context(|| format!("reading transcript {}", source.display()))?;
    let (scenario, turns, calls) = scenario(&transcript)?;
    let out = match out {
        Some(out) => PathBuf::from(out),
        None => private_dir()?.join(default_name(&source)?),
    };
    write_private(&out, &scenario, &transcript.sources, force)
        .with_context(|| format!("writing scenario {}", out.display()))?;
    println!(
        "Wrote {} ({turns} turns, {calls} tool calls, {} subagents).",
        out.display(),
        transcript.subagents
    );
    if transcript.unreadable > 0 {
        println!(
            "Left out {} lines that are not JSON.",
            transcript.unreadable
        );
    }
    println!("It is private: it contains the conversation. Do not commit or share it.");
    Ok(ExitCode::SUCCESS)
}

fn read(path: &Path) -> anyhow::Result<Transcript> {
    let (lines, unreadable) = json_lines(path)?;
    let mut transcript = if lines.iter().any(codex::is_line) {
        codex::read(&lines)?
    } else if lines.iter().any(claude::is_line) {
        claude::read(path, &lines)?
    } else {
        anyhow::bail!("this is neither a Claude Code nor a Codex transcript");
    };
    transcript.sources.push(path.to_path_buf());
    transcript.unreadable += unreadable;
    Ok(transcript)
}

/// The JSON values of a file, and how many lines were none.
fn json_lines(path: &Path) -> anyhow::Result<(Vec<Value>, usize)> {
    let mut values = Vec::new();
    let mut unreadable = 0;
    for line in BufReader::new(File::open(path)?).split(b'\n') {
        let line = line?;
        if line.trim_ascii().is_empty() {
            continue;
        }
        match serde_json::from_slice(&line) {
            Ok(value) => values.push(value),
            Err(_) => unreadable += 1,
        }
    }
    Ok((values, unreadable))
}

#[derive(Default)]
struct TurnDraft {
    prompt: String,
    start: i64,
    cancelled: bool,
    events: Vec<(i64, Value)>,
}

/// The scenario, with its number of turns and of tool calls.
fn scenario(transcript: &Transcript) -> anyhow::Result<(Value, usize, usize)> {
    let mut order: Vec<&Timed> = transcript.events.iter().collect();
    order.sort_by_key(|timed| timed.ms);
    let ended = ended_calls(&order);
    let mut turns: Vec<TurnDraft> = Vec::new();
    let mut calls = 0;
    // Calls of the current turn that never end; the turn ends them.
    let mut lost: Vec<String> = Vec::new();
    for Timed { ms, event } in order {
        if let Event::Prompt(prompt) = event {
            end_turn(turns.last_mut(), &mut lost);
            turns.push(TurnDraft {
                prompt: prompt.clone(),
                start: *ms,
                ..TurnDraft::default()
            });
            continue;
        }
        if turns.is_empty() {
            turns.push(TurnDraft {
                start: *ms,
                ..TurnDraft::default()
            });
        }
        let Some(turn) = turns.last_mut() else {
            continue;
        };
        match event {
            Event::Prompt(_) => {}
            Event::Cancelled => turn.cancelled = true,
            Event::Text(text) => turn.events.push((*ms, json!({ "text": text }))),
            Event::Thought(text) => turn.events.push((*ms, json!({ "thought": text }))),
            Event::Update(update) => {
                if update["sessionUpdate"] == "tool_call" {
                    calls += 1;
                    let id = text(update, "toolCallId");
                    if !ended.contains(id) {
                        lost.push(id.to_string());
                    }
                }
                turn.events.push((*ms, json!({ "update": update })));
            }
        }
    }
    end_turn(turns.last_mut(), &mut lost);
    turns.retain(|turn| turn.cancelled || !turn.events.is_empty());
    anyhow::ensure!(!turns.is_empty(), "the transcript has no agent turns");

    let turns: Vec<Value> = turns
        .iter()
        .map(|turn| draft_to_json(turn, transcript.cwd.as_deref()))
        .collect();
    check_steps(&turns)?;
    let count = turns.len();
    let scenario = json!({
        "agent_info": { "title": format!("{} replay", transcript.agent) },
        "in_order": true,
        "cancel_open_calls": true,
        "turns": turns,
    });
    // The parser's message could quote the transcript.
    Scenario::parse(&scenario.to_string())
        .map_err(|_| anyhow::anyhow!("the result is not a valid scenario; this is a bug"))?;
    Ok((scenario, count, calls))
}

/// Ids of the tool calls that some update ends.
fn ended_calls(events: &[&Timed]) -> BTreeSet<String> {
    events
        .iter()
        .filter_map(|timed| match &timed.event {
            Event::Update(update) => Some(update),
            _ => None,
        })
        .filter(|update| matches!(text(update, "status"), "completed" | "failed"))
        .map(|update| text(update, "toolCallId").to_string())
        .collect()
}

fn end_turn(turn: Option<&mut TurnDraft>, lost: &mut Vec<String>) {
    let Some(turn) = turn else { return };
    let last = turn.events.last().map_or(turn.start, |(ms, _)| *ms);
    for id in lost.drain(..) {
        let update = json!({
            "sessionUpdate": "tool_call_update", "toolCallId": id, "status": "failed",
        });
        turn.events.push((last, json!({ "update": update })));
    }
}

fn draft_to_json(turn: &TurnDraft, cwd: Option<&str>) -> Value {
    let mut steps = Vec::new();
    let mut before = turn.start;
    for (ms, step) in &turn.events {
        let pause = (ms - before).clamp(0, MAX_PAUSE_MS);
        before = *ms;
        let mut step = step.clone();
        if let Some(cwd) = cwd {
            relocate(&mut step, cwd);
        }
        if pause < MIN_PAUSE_MS {
            steps.push(step);
            continue;
        }
        // The time before a text is the time it took to write it.
        let kind = ["text", "thought"]
            .into_iter()
            .find(|kind| step.get(kind).is_some());
        if let Some(kind) = kind {
            let text = step[kind].take();
            step[kind] = json!({ "text": text, "ms": pause });
        } else {
            steps.push(json!({ "sleep_ms": pause }));
        }
        steps.push(step);
    }
    let first_line = turn.prompt.trim().lines().next().unwrap_or("");
    json!({
        "match": first_line.chars().take(MAX_MATCH_CHARS).collect::<String>(),
        "steps": steps,
        "stop_reason": if turn.cancelled { "cancelled" } else { "end_turn" },
    })
}

/// Says which step is wrong without quoting it.
fn check_steps(turns: &[Value]) -> anyhow::Result<()> {
    for (turn_index, turn) in turns.iter().enumerate() {
        let steps = turn["steps"].as_array().into_iter().flatten();
        for (index, step) in steps.enumerate() {
            anyhow::ensure!(
                serde_json::from_value::<Step>(step.clone()).is_ok(),
                "turn {}, step {} of the result is not valid; this is a bug",
                turn_index + 1,
                index + 1
            );
        }
    }
    Ok(())
}

/// Puts `{{cwd}}` for the transcript's folder, so paths fit where it is replayed.
fn relocate(value: &mut Value, cwd: &str) {
    match value {
        Value::String(text) => {
            if text.contains(cwd) {
                *text = relocate_text(text, cwd);
            }
        }
        Value::Array(items) => items.iter_mut().for_each(|item| relocate(item, cwd)),
        Value::Object(map) => map.values_mut().for_each(|item| relocate(item, cwd)),
        Value::Null | Value::Bool(_) | Value::Number(_) => {}
    }
}

fn relocate_text(text: &str, cwd: &str) -> String {
    // `/` or `C:\` would match far more than the folder.
    if Path::new(cwd).parent().is_none() {
        return text.to_string();
    }
    let mut out = String::with_capacity(text.len());
    let mut rest = text;
    while let Some(start) = rest.find(cwd) {
        let after = &rest[start + cwd.len()..];
        // `/work/app` is not a part of `/work/app-old`.
        let longer_name = after
            .chars()
            .next()
            .is_some_and(|c| c.is_alphanumeric() || matches!(c, '-' | '_'));
        out.push_str(&rest[..start]);
        out.push_str(if longer_name { cwd } else { "{{cwd}}" });
        rest = after;
    }
    out.push_str(rest);
    out
}

fn default_name(source: &Path) -> anyhow::Result<OsString> {
    let mut name = source
        .file_stem()
        .context("the transcript has no file name")?
        .to_os_string();
    name.push(".json");
    Ok(name)
}

/// Creates the default folder, which hides itself from git.
fn private_dir() -> anyhow::Result<PathBuf> {
    let dir = PathBuf::from(PRIVATE_DIR);
    let mut builder = std::fs::DirBuilder::new();
    builder.recursive(true);
    #[cfg(unix)]
    std::os::unix::fs::DirBuilderExt::mode(&mut builder, 0o700);
    builder
        .create(&dir)
        .with_context(|| format!("creating {}", dir.display()))?;
    let ignore = dir.join(".gitignore");
    if !ignore.exists() {
        std::fs::write(&ignore, "*\n").with_context(|| format!("writing {}", ignore.display()))?;
    }
    Ok(dir)
}

/// Writes a new file and moves it into place, so that no existing file is
/// ever written to.
fn write_private(
    out: &Path,
    scenario: &Value,
    sources: &[PathBuf],
    force: bool,
) -> anyhow::Result<()> {
    let name = out.file_name().context("not a file path")?;
    let dir = match out.parent() {
        Some(dir) if !dir.as_os_str().is_empty() => dir,
        _ => Path::new("."),
    };
    let target = dir.canonicalize()?.join(name);
    for source in sources {
        let same = target
            .canonicalize()
            .is_ok_and(|target| source.canonicalize().is_ok_and(|source| source == target));
        anyhow::ensure!(!same, "this is a transcript; it must not be changed");
    }
    anyhow::ensure!(
        force || std::fs::symlink_metadata(&target).is_err(),
        "the file exists already; use --force to replace it"
    );
    let mut temporary = OsString::from(".");
    temporary.push(name);
    temporary.push(format!(".{}.tmp", std::process::id()));
    let temporary = target.with_file_name(temporary);
    let mut options = File::options();
    options.write(true).create_new(true);
    #[cfg(unix)]
    std::os::unix::fs::OpenOptionsExt::mode(&mut options, 0o600);
    let mut file = options.open(&temporary)?;
    let written = serde_json::to_vec_pretty(scenario)
        .map_err(std::io::Error::from)
        .and_then(|bytes| file.write_all(&bytes))
        .and_then(|()| file.write_all(b"\n"));
    drop(file);
    if let Err(err) = written.and_then(|()| std::fs::rename(&temporary, &target)) {
        std::fs::remove_file(&temporary).ok();
        return Err(err.into());
    }
    Ok(())
}

/// A string field, or nothing.
fn text<'a>(value: &'a Value, key: &str) -> &'a str {
    value[key].as_str().unwrap_or("")
}

/// The line's `timestamp` in milliseconds.
fn timestamp(line: &Value) -> Option<i64> {
    let at = chrono::DateTime::parse_from_rfc3339(line["timestamp"].as_str()?).ok()?;
    Some(at.timestamp_millis())
}

/// A tool call's `content` entry.
fn text_content(text: &str) -> Value {
    json!({ "type": "content", "content": { "type": "text", "text": text } })
}

/// `path` as seen from `cwd`, for titles.
fn short_path<'a>(path: &'a str, cwd: Option<&str>) -> &'a str {
    cwd.and_then(|cwd| path.strip_prefix(cwd))
        .and_then(|rest| rest.strip_prefix(['/', '\\']))
        .unwrap_or(path)
}

#[cfg(test)]
mod tests {
    use super::*;
    use pretty_assertions::assert_eq;

    #[test]
    fn only_the_folder_itself_is_relocated() {
        assert_eq!(
            relocate_text(
                "cd /w/app && ls /w/app/src /w/app-old /w/application",
                "/w/app"
            ),
            "cd {{cwd}} && ls {{cwd}}/src /w/app-old /w/application"
        );
        assert_eq!(relocate_text("/etc /", "/"), "/etc /");
    }

    #[test]
    fn titles_use_paths_below_the_folder() {
        assert_eq!(short_path("/w/app/src/a.rs", Some("/w/app")), "src/a.rs");
        assert_eq!(
            short_path("/w/app-old/a.rs", Some("/w/app")),
            "/w/app-old/a.rs"
        );
        assert_eq!(short_path("/etc/hosts", None), "/etc/hosts");
    }
}
