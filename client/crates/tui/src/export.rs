//! The conversation as text to keep: Markdown for `/export`, replies and
//! their code for `/copy`.

use acp_client::schema as acp;
use sub_core::{Asked, Block, BlockKind, NoticeLevel, StepState, ToolCall, ToolContent};

/// The whole conversation as Markdown. Thoughts are left out.
pub fn markdown(title: Option<&str>, agent: &str, blocks: &[Block]) -> String {
    let mut out = format!("# {}\n", title.unwrap_or("Conversation"));
    for block in blocks {
        let part = match &block.kind {
            BlockKind::User(text) => format!("## You\n\n{text}"),
            BlockKind::Agent { text, .. } => format!("## {agent}\n\n{text}"),
            BlockKind::Thought { .. } => continue,
            BlockKind::Shell(shell) => {
                format!("**!{}**{}", shell.command, fenced("", &shell.output))
            }
            BlockKind::Tool(call) => {
                let mut part = format!("**{}** ({})", call.title, status(call));
                for content in &call.content {
                    match content {
                        ToolContent::Text(text) => part.push_str(&fenced("", text)),
                        ToolContent::Diff { path, .. } => {
                            part.push_str(&format!("\n\nChanged `{path}`"));
                        }
                        ToolContent::Other(text) => part.push_str(&format!("\n\n{text}")),
                    }
                }
                if let Some(asked) = &call.asked {
                    part.push_str(&format!("\n\n{}", answers(asked)));
                }
                part
            }
            BlockKind::Asked(asked) => answers(asked),
            BlockKind::Plan(steps) => steps
                .iter()
                .map(|step| {
                    let (mark, note) = match step.state {
                        StepState::Done => ("x", ""),
                        StepState::Skipped => (" ", " (skipped)"),
                        StepState::Failed => (" ", " (failed)"),
                        StepState::Stopped => (" ", " (stopped)"),
                        StepState::Active | StepState::Pending => (" ", ""),
                    };
                    format!("- [{mark}] {}{note}", step.text)
                })
                .collect::<Vec<_>>()
                .join("\n"),
            BlockKind::Notice { level, text } => match level {
                NoticeLevel::Info => format!("> {text}"),
                _ => format!("> **{text}**"),
            },
        };
        out.push('\n');
        out.push_str(part.trim_end());
        out.push('\n');
    }
    out
}

fn answers(asked: &Asked) -> String {
    let rows = asked.answers.iter().map(|row| {
        let answer = row.answer.as_deref().unwrap_or("(no answer)");
        format!("- {}\n  **{answer}**", row.question)
    });
    rows.collect::<Vec<_>>().join("\n")
}

fn status(call: &ToolCall) -> &'static str {
    match call.status {
        _ if call.rejected() => "rejected",
        _ if call.stopped() => "stopped",
        acp::ToolCallStatus::Completed => "done",
        acp::ToolCallStatus::Failed => "failed",
        acp::ToolCallStatus::InProgress => "running",
        _ => "pending",
    }
}

/// `text` in a code fence long enough not to end inside it.
fn fenced(language: &str, text: &str) -> String {
    let mut fence = "```".to_string();
    while text.contains(&fence) {
        fence.push('`');
    }
    format!("\n\n{fence}{language}\n{}\n{fence}", text.trim_end())
}

/// The agent's replies, newest first.
pub fn replies(blocks: &[Block]) -> Vec<&str> {
    blocks
        .iter()
        .rev()
        .filter_map(|block| match &block.kind {
            BlockKind::Agent { text, .. } if !text.trim().is_empty() => Some(text.as_str()),
            _ => None,
        })
        .collect()
}

/// A fenced code block: its language and its text.
#[derive(Debug, PartialEq, Eq)]
pub struct Code {
    pub language: String,
    pub text: String,
}

/// The fenced code blocks of Markdown, in order.
pub fn code_blocks(markdown: &str) -> Vec<Code> {
    let mut found = Vec::new();
    let mut open: Option<(String, String, Code)> = None;
    for line in markdown.lines() {
        let trimmed = line.trim_start();
        if let Some((indent, fence, mut code)) = open.take() {
            let closing = trimmed.starts_with(&fence)
                && trimmed.trim_end().chars().all(|c| fence.starts_with(c));
            if closing {
                found.push(code);
                continue;
            }
            let line = line.strip_prefix(indent.as_str()).unwrap_or(line);
            code.text.push_str(line);
            code.text.push('\n');
            open = Some((indent, fence, code));
            continue;
        }
        let mark = trimmed.chars().next().filter(|c| *c == '`' || *c == '~');
        let Some(mark) = mark else { continue };
        let length = trimmed.chars().take_while(|c| *c == mark).count();
        if length < 3 {
            continue;
        }
        let indent = line[..line.len() - trimmed.len()].to_string();
        let fence = mark.to_string().repeat(length);
        let language = trimmed[length..].split_whitespace().next().unwrap_or("");
        open = Some((
            indent,
            fence,
            Code {
                language: language.to_string(),
                text: String::new(),
            },
        ));
    }
    // An unclosed block runs to the end, as Markdown has it.
    found.extend(open.map(|(_, _, code)| code));
    found
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn code_blocks_are_found_with_their_language() {
        let text = "Try:\n```rust\nfn main() {}\n```\nand\n  ~~~~\n  a\n  ```\n  ~~~~\n";
        let found = code_blocks(text);
        assert_eq!(found.len(), 2);
        assert_eq!(found[0].language, "rust");
        assert_eq!(found[0].text, "fn main() {}\n");
        assert_eq!(found[1].text, "a\n```\n");
    }

    #[test]
    fn a_fence_inside_tool_output_does_not_end_it() {
        assert_eq!(fenced("", "a\n```\nb"), "\n\n````\na\n```\nb\n````");
    }
}
