//! What a tool call does, whichever agent made it.
//!
//! Harnesses name their tools and shape their input differently. This is the
//! only place that knows: the tool's name decides, then the ACP kind.
//! How the result looks is up to the front end.

use acp_client::schema as acp;
use serde_json::Value;

use crate::{Block, BlockKind, Step, StepState, ToolCall, ToolContent};

#[derive(Debug, Clone, PartialEq)]
pub enum Activity {
    Run(Run),
    Edit(Vec<Edited>),
    /// Looks at a file.
    Read {
        path: String,
    },
    /// Looks for files or text.
    Search {
        what: Option<String>,
        /// The folder; alone, its files are listed.
        path: Option<String>,
    },
    Web(Web),
    /// A subagent's work: [`ToolCall::children`] and [`ToolCall::said`].
    Agent {
        /// The kind of subagent, e.g. `Explore`.
        name: Option<String>,
        prompt: Option<String>,
        /// Markdown.
        result: Option<String>,
    },
    /// Asks the user these questions; see [`ToolCall::asked`].
    Ask(Vec<String>),
    /// A plan (Markdown) that the user approves or sends back.
    Plan(String),
    /// Anything else: show the title, the input and the output.
    Other,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Run {
    pub command: String,
    pub output: String,
    pub exit_code: Option<i32>,
}

/// The change of one file. `old` is `None` for a new file; `new` is empty
/// for a deleted one. Both may be just the changed parts of the file.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Edited {
    pub path: String,
    pub old: Option<String>,
    pub new: String,
    /// The number of the first line in the file, if known.
    pub line: Option<u32>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Web {
    /// What was searched for, or the address of the page.
    pub what: String,
    pub search: bool,
    /// The sites found, without repetition.
    pub sites: Vec<String>,
    pub output: String,
}

/// Neighbouring blocks that a front end may show as one.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Group {
    /// Reads and searches.
    Explore,
    Agents,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Sort {
    Run,
    Edit,
    Read,
    Search,
    WebSearch,
    WebFetch,
    Agent,
    Ask,
    Plan,
    Other,
}

impl Block {
    pub fn group(&self) -> Option<Group> {
        match &self.kind {
            BlockKind::Tool(call) => match sort(call) {
                Sort::Read | Sort::Search => Some(Group::Explore),
                Sort::Agent => Some(Group::Agents),
                _ => None,
            },
            _ => None,
        }
    }
}

impl ToolCall {
    pub fn activity(&self) -> Activity {
        let input = |keys: &[&str]| input(self, keys);
        match sort(self) {
            Sort::Run => Activity::Run(run(self)),
            Sort::Edit => Activity::Edit(edits(self)),
            Sort::Read => Activity::Read {
                path: input(&["file_path", "path", "notebook_path"])
                    .or_else(|| self.locations.first().map(|(path, _)| path.clone()))
                    .unwrap_or_else(|| title_without(&self.title, "Read ")),
            },
            Sort::Search => Activity::Search {
                what: input(&["pattern", "query", "glob", "glob_pattern"]),
                path: input(&["path", "dir_path", "directory"]),
            },
            sort @ (Sort::WebSearch | Sort::WebFetch) => {
                let search = sort == Sort::WebSearch;
                let output = self.output();
                Activity::Web(Web {
                    what: input(if search { &["query"] } else { &["url"] })
                        .unwrap_or_else(|| title_without(&self.title, "Fetch ")),
                    search,
                    sites: if search { sites(&output) } else { Vec::new() },
                    output,
                })
            }
            Sort::Agent => {
                let prompt = input(&["prompt", "message"]);
                // While it runs, Claude's adapter gives the prompt as content.
                let result = Some(self.output())
                    .filter(|text| self.finished() && !text.is_empty())
                    .filter(|text| Some(text.trim()) != prompt.as_deref().map(str::trim));
                Activity::Agent {
                    name: input(&["subagent_type", "agent_type"]),
                    prompt,
                    result,
                }
            }
            Sort::Ask => Activity::Ask(questions(self)),
            Sort::Plan => Activity::Plan(input(&["plan"]).unwrap_or_else(|| self.output())),
            Sort::Other => Activity::Other,
        }
    }

    /// The text it returned, without a code fence around it.
    pub fn output(&self) -> String {
        let texts: Vec<&str> = self
            .content
            .iter()
            .filter_map(|content| match content {
                ToolContent::Text(text) => Some(unfenced(text)),
                _ => None,
            })
            .collect();
        if !texts.is_empty() || !self.content.is_empty() {
            return texts.join("\n");
        }
        // Some agents report only raw output.
        match &self.raw_output {
            Some(Value::String(text)) => text.clone(),
            Some(raw) => ["output", "stdout", "aggregated_output", "error"]
                .iter()
                .find_map(|key| raw.get(key).and_then(Value::as_str))
                .unwrap_or_default()
                .to_string(),
            None => String::new(),
        }
    }
}

fn sort(call: &ToolCall) -> Sort {
    if call.subagent {
        return Sort::Agent;
    }
    if call.asked.is_some() {
        return Sort::Ask;
    }
    let name = call.name.as_deref().unwrap_or_default();
    // The tools that work on the user's computer for a cloud agent.
    let name = name.strip_prefix("mcp__remote__").unwrap_or(name);
    match name {
        "Bash" | "PowerShell" | "bash" | "exec_command" => return Sort::Run,
        "Edit" | "MultiEdit" | "Write" | "NotebookEdit" | "apply_patch" => return Sort::Edit,
        "Read" | "read_file" => return Sort::Read,
        "Glob" | "Grep" | "LS" | "grep_files" | "list_dir" => return Sort::Search,
        "WebSearch" => return Sort::WebSearch,
        "WebFetch" => return Sort::WebFetch,
        "AskUserQuestion" => return Sort::Ask,
        "ExitPlanMode" => return Sort::Plan,
        _ => {}
    }
    if is_named(call, "ask_question") {
        return Sort::Ask;
    }
    let diffs = call
        .content
        .iter()
        .any(|content| matches!(content, ToolContent::Diff { .. }));
    match call.kind {
        acp::ToolKind::Execute => Sort::Run,
        _ if diffs => Sort::Edit,
        acp::ToolKind::Read => Sort::Read,
        acp::ToolKind::Search => Sort::Search,
        acp::ToolKind::Fetch if input(call, &["query"]).is_some() => Sort::WebSearch,
        acp::ToolKind::Fetch if input(call, &["url"]).is_some() => Sort::WebFetch,
        _ => Sort::Other,
    }
}

/// Antigravity gives a tool's name only in the title: `Run ask_question`.
fn is_named(call: &ToolCall, name: &str) -> bool {
    let title = call.title.strip_prefix("Run ").unwrap_or(&call.title);
    title == name || call.name.as_deref() == Some(name)
}

/// This call does nothing but set the checklist, see [`steps`].
pub(crate) fn sets_steps(call: &ToolCall) -> bool {
    is_named(call, "update_steps")
}

/// The checklist of such a call; `None` if any of it is not understood.
pub(crate) fn steps(call: &ToolCall) -> Option<Vec<Step>> {
    let steps = call.raw_input.as_ref()?.get("steps")?.as_array()?;
    let step = |step: &Value| {
        Some(Step {
            text: step.get("title")?.as_str()?.to_string(),
            state: match step.get("status")?.as_str()? {
                "pending" => StepState::Pending,
                "in_progress" => StepState::Active,
                "done" => StepState::Done,
                "skipped" => StepState::Skipped,
                "failed" => StepState::Failed,
                _ => return None,
            },
        })
    };
    steps.iter().map(step).collect()
}

fn questions(call: &ToolCall) -> Vec<String> {
    let input = call.raw_input.as_ref();
    let list = input.and_then(|input| input.get("questions")?.as_array());
    let text = |question: &Value| Some(question.get("question")?.as_str()?.to_string());
    list.into_iter().flatten().filter_map(text).collect()
}

fn input(call: &ToolCall, keys: &[&str]) -> Option<String> {
    let input = call.raw_input.as_ref()?;
    keys.iter()
        .find_map(|key| input.get(key)?.as_str())
        .filter(|text| !text.is_empty())
        .map(str::to_string)
}

fn title_without(title: &str, verb: &str) -> String {
    title.strip_prefix(verb).unwrap_or(title).to_string()
}

fn run(call: &ToolCall) -> Run {
    let raw = call.raw_input.as_ref();
    let words = || {
        let words = raw?.get("command")?.as_array()?;
        let words: Vec<&str> = words.iter().filter_map(Value::as_str).collect();
        (!words.is_empty()).then(|| words.join(" "))
    };
    let command = input(call, &["command", "cmd"])
        .or_else(words)
        .unwrap_or_else(|| call.title.clone());
    let mut output = call.output();
    let reported = call.raw_output.as_ref().and_then(|raw| {
        let code = raw.get("exit_code").or_else(|| raw.get("exitCode"))?;
        i32::try_from(code.as_i64()?).ok()
    });
    let mut exit_code = call.exit_code.or(reported);
    if call.status == acp::ToolCallStatus::Failed
        && let Some((code, rest)) = failure(&output)
    {
        exit_code = exit_code.or(Some(code));
        output = rest;
    }
    if output.trim() == "(no output)" {
        output.clear();
    }
    Run {
        command,
        output,
        exit_code,
    }
}

/// The exit code that a failed command's output mentions: Claude Code puts
/// it in the first line, the gate's shell in the last.
fn failure(output: &str) -> Option<(i32, String)> {
    let (first, rest) = output.split_once('\n').unwrap_or((output, ""));
    if let Some(code) = first.strip_prefix("Exit code ")
        && let Ok(code) = code.trim().parse()
    {
        return Some((code, rest.to_string()));
    }
    let text = output.trim_end();
    let (rest, last) = text.rsplit_once('\n').unwrap_or(("", text));
    let code = last.strip_prefix("[exit status ")?.strip_suffix(']')?;
    Some((code.parse().ok()?, rest.to_string()))
}

fn edits(call: &ToolCall) -> Vec<Edited> {
    let mut shown: Vec<Edited> = call
        .content
        .iter()
        .filter_map(|content| match content {
            ToolContent::Diff { path, old, new } => Some(Edited {
                path: path.clone(),
                old: old.clone(),
                new: new.clone(),
                line: None,
            }),
            _ => None,
        })
        .collect();
    if !shown.is_empty() {
        // Claude's adapter gives the place of each changed part, but only
        // once the edit is done.
        let mut places = call.locations.iter();
        let placed = shown.len() == call.locations.len();
        let part = matches!(call.name.as_deref(), Some("Edit" | "MultiEdit"));
        for index in 0..shown.len() {
            let path = &shown[index].path;
            let line = places.next().filter(|(at, _)| placed && at == path);
            let line = line.and_then(|(_, line)| *line).filter(|line| *line > 0);
            // By the protocol a diff has the whole file.
            let whole = !part && shown.iter().filter(|edit| edit.path == *path).count() == 1;
            shown[index].line = line.or(whole.then_some(1));
        }
        return shown;
    }
    // Tools of the gate come without a diff; their input says it all.
    if let Some(patch) = input(call, &["input", "patch"]) {
        return patched(&patch);
    }
    let Some(path) = input(call, &["file_path", "path", "notebook_path"]) else {
        return Vec::new();
    };
    let raw = call.raw_input.as_ref();
    let text =
        |value: &Value, key: &str| value.get(key).and_then(Value::as_str).map(str::to_string);
    let one = |value: &Value| {
        Some(Edited {
            path: path.clone(),
            old: Some(text(value, "old_string")?),
            new: text(value, "new_string")?,
            line: None,
        })
    };
    if let Some(content) = raw.and_then(|raw| text(raw, "content")) {
        return vec![Edited {
            path,
            old: None,
            new: content,
            line: Some(1),
        }];
    }
    match raw
        .and_then(|raw| raw.get("edits"))
        .and_then(Value::as_array)
    {
        Some(edits) => edits.iter().filter_map(one).collect(),
        None => raw.and_then(one).into_iter().collect(),
    }
}

/// The files of an `apply_patch` envelope, as their changed parts.
fn patched(patch: &str) -> Vec<Edited> {
    let mut files: Vec<Edited> = Vec::new();
    for line in patch.lines() {
        let start = [
            ("*** Add File: ", None),
            ("*** Update File: ", Some(String::new())),
            ("*** Delete File: ", Some(String::new())),
        ]
        .into_iter()
        .find_map(|(mark, old)| Some((line.strip_prefix(mark)?, old)));
        if let Some((path, old)) = start {
            files.push(Edited {
                path: path.trim().to_string(),
                line: old.is_none().then_some(1),
                old,
                new: String::new(),
            });
            continue;
        }
        let Some(file) = files.last_mut() else {
            continue;
        };
        if line.starts_with("***") || line.starts_with("@@") {
            continue;
        }
        let (sign, text) = line.split_at_checked(1).unwrap_or((" ", ""));
        if sign != "+"
            && let Some(old) = &mut file.old
        {
            old.push_str(text);
            old.push('\n');
        }
        if sign != "-" {
            file.new.push_str(text);
            file.new.push('\n');
        }
    }
    files
}

/// Text without the code fence that some adapters put around output.
fn unfenced(text: &str) -> &str {
    let inner = || {
        let text = text.trim_end();
        // A longer fence is put around text that has fences itself.
        let fence = &text[..text.len() - text.trim_start_matches('`').len()];
        if fence.len() < 3 {
            return None;
        }
        let rest = text.strip_prefix(fence)?.strip_suffix(fence)?;
        let (language, body) = rest.split_once('\n')?;
        // More than one fenced part: the text is Markdown of its own.
        let one =
            !language.contains([' ', '`']) && !format!("\n{body}").contains(&format!("\n{fence}"));
        one.then_some(body)
    };
    inner().map_or(text, |body| body.strip_suffix('\n').unwrap_or(body))
}

/// The hosts of the addresses in a text, in order.
fn sites(text: &str) -> Vec<String> {
    let mut found: Vec<String> = Vec::new();
    for rest in text.split("://").skip(1) {
        let host: String = rest
            .chars()
            .take_while(|c| c.is_alphanumeric() || matches!(c, '.' | '-'))
            .collect();
        let host = host.strip_prefix("www.").unwrap_or(&host).to_string();
        if host.contains('.') && !found.contains(&host) {
            found.push(host);
        }
    }
    found
}
