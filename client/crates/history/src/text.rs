//! ACP `session/update`s as text: what the user and the agent said, and a
//! line for each tool call. Reasoning, plans, tool output and pictures are
//! left out.

use serde_json::Value;

use super::added_context;

/// Longest message and tool title, and most text of one conversation.
const MESSAGE: usize = 16 << 10;
const TITLE: usize = 200;
const TOTAL: usize = 512 << 10;

const REMOVED: &str = "[line removed: it may hold a secret]";
/// sub reports a command the user ran with these words.
const SHELL_REPORT: &str = "I ran this command myself in ";

#[derive(Clone, Copy, PartialEq, Eq)]
enum Role {
    User,
    Agent,
}

enum Entry {
    Said {
        role: Role,
        message: Option<String>,
        text: String,
    },
    Tool {
        id: String,
        title: String,
        failed: bool,
    },
}

/// Collects the updates of one conversation.
#[derive(Default)]
pub struct Dialogue {
    entries: Vec<Entry>,
}

impl Dialogue {
    pub fn add(&mut self, update: &Value) {
        // A subagent's work belongs to the call that started it.
        if !update["_meta"]["claudeCode"]["parentToolUseId"].is_null() {
            return;
        }
        match update["sessionUpdate"].as_str() {
            Some("user_message_chunk") => self.say(Role::User, update),
            Some("agent_message_chunk") => self.say(Role::Agent, update),
            Some("tool_call" | "tool_call_update") => self.tool(update),
            _ => {}
        }
    }

    /// Nobody said anything.
    pub fn is_empty(&self) -> bool {
        !self
            .entries
            .iter()
            .any(|entry| matches!(entry, Entry::Said { .. }))
    }

    fn say(&mut self, role: Role, update: &Value) {
        let content = &update["content"];
        let said = match content["type"].as_str() {
            Some("text") => content["text"].as_str().unwrap_or(""),
            Some("image") => "[image]",
            Some("resource_link") => content["name"].as_str().unwrap_or("[file]"),
            _ => return,
        };
        if role == Role::User && not_typed(said) {
            return;
        }
        let id = update["messageId"].as_str();
        if let Some(Entry::Said {
            role: last,
            message,
            text,
        }) = self.entries.last_mut()
            && *last == role
        {
            // Pieces of an answer; the user's parts and other messages are
            // whole.
            if role == Role::User {
                text.push('\n');
            } else if id != message.as_deref() {
                text.push_str("\n\n");
                *message = id.map(str::to_string);
            }
            append(text, said);
            return;
        }
        if said.is_empty() {
            return;
        }
        let mut text = String::new();
        append(&mut text, said);
        self.entries.push(Entry::Said {
            role,
            message: id.map(str::to_string),
            text,
        });
    }

    fn tool(&mut self, update: &Value) {
        let Some(call) = update["toolCallId"].as_str() else {
            return;
        };
        let at = self
            .entries
            .iter()
            .rposition(|entry| matches!(entry, Entry::Tool { id, .. } if id == call));
        let at = at.unwrap_or_else(|| {
            self.entries.push(Entry::Tool {
                id: call.to_string(),
                title: String::new(),
                failed: false,
            });
            self.entries.len() - 1
        });
        if let Some(Entry::Tool { title, failed, .. }) = self.entries.get_mut(at) {
            if let Some(new) = update["title"].as_str().filter(|new| !new.is_empty()) {
                *title = one_line(new, TITLE);
            }
            if let Some(status) = update["status"].as_str() {
                *failed = status == "failed";
            }
        }
    }

    /// The conversation as Markdown. Of a long one, the first request and
    /// the end.
    pub fn text(&self) -> String {
        let mut parts = Vec::new();
        let mut tools = false;
        for entry in &self.entries {
            match entry {
                Entry::Said { role, text, .. } => {
                    let text = clean(text);
                    if text.trim().is_empty() {
                        continue;
                    }
                    let name = match role {
                        Role::User => "User",
                        Role::Agent => "Assistant",
                    };
                    parts.push(format!("\n## {name}\n\n{}\n", text.trim()));
                    tools = false;
                }
                Entry::Tool { title, failed, .. } => {
                    let title = match title.as_str() {
                        "" => "tool",
                        title if holds_secret(title) => REMOVED,
                        title => title,
                    };
                    let gap = if tools { "" } else { "\n" };
                    let end = if *failed { " (failed)" } else { "" };
                    parts.push(format!("{gap}- Tool: {title}{end}\n"));
                    tools = true;
                }
            }
        }
        let Some((first, rest)) = parts.split_first() else {
            return String::new();
        };
        let mut room = TOTAL.saturating_sub(first.len());
        let kept = rest
            .iter()
            .rev()
            .take_while(|part| {
                let fits = part.len() <= room;
                room = room.saturating_sub(part.len());
                fits
            })
            .count();
        let left_out = rest.len() - kept;
        let mut out = first.clone();
        if left_out > 0 {
            out.push_str(&format!("\n[{left_out} earlier entries left out]\n"));
        }
        out.extend(rest[left_out..].iter().map(String::as_str));
        out
    }
}

/// Adds as much as a message may have.
fn append(text: &mut String, more: &str) {
    if text.len() >= MESSAGE {
        return;
    }
    let room = more.floor_char_boundary(MESSAGE - text.len());
    text.push_str(&more[..room]);
    if room < more.len() {
        text.push_str("\n[cut]");
    }
}

/// Notes of sub, reports of commands, and what programs put in the user's
/// place inside tags such as `<system-reminder>`.
fn not_typed(text: &str) -> bool {
    let text = text.trim_start();
    added_context(text)
        || text.starts_with(SHELL_REPORT)
        || text
            .strip_prefix('<')
            .and_then(|rest| rest.split_once('>'))
            .is_some_and(|(tag, _)| {
                tag.contains(['-', '_'])
                    && tag
                        .chars()
                        .all(|c| c.is_ascii_lowercase() || matches!(c, '-' | '_'))
            })
}

/// Without control characters and without lines that may hold a secret.
fn clean(text: &str) -> String {
    let mut out: Vec<String> = Vec::new();
    let mut key = false;
    for line in text.lines() {
        let line: String = line
            .chars()
            .filter(|c| *c == '\t' || !c.is_control())
            .collect();
        if line.contains("PRIVATE KEY-----") {
            key = line.contains("-----BEGIN");
        } else if !key && !holds_secret(&line) {
            out.push(line);
            continue;
        }
        if out.last().is_none_or(|last| last != REMOVED) {
            out.push(REMOVED.to_string());
        }
    }
    out.join("\n")
}

/// Whether a line seems to have a secret's value in it. Talk about tokens
/// and passwords is the subject of many projects, so the word alone, which
/// [`likely_secret`](sub_wire::privacy::likely_secret) goes by, is not
/// enough here.
pub fn holds_secret(line: &str) -> bool {
    let word = |c: char| !c.is_ascii_alphanumeric() && !"-_+=".contains(c);
    let mixed = |part: &str| {
        part.bytes().any(|b| b.is_ascii_digit()) && part.bytes().any(|b| b.is_ascii_alphabetic())
    };
    // A long run of letters and digits needs no name to be a key.
    if line
        .split(|c: char| !c.is_ascii_alphanumeric())
        .any(|part| part.len() >= 32 && mixed(part))
    {
        return true;
    }
    sub_wire::privacy::likely_secret(line)
        && (line.contains([':', '=', '：'])
            || line.to_ascii_lowercase().contains("bearer ")
            || line.split(word).any(|part| part.len() >= 6 && mixed(part)))
}

/// `text` on one line, at most `most` characters long.
pub fn one_line(text: &str, most: usize) -> String {
    let text: String = text
        .chars()
        .map(|c| if c.is_control() { ' ' } else { c })
        .collect();
    let text = text.split_whitespace().collect::<Vec<_>>().join(" ");
    if text.chars().count() <= most {
        return text;
    }
    text.chars()
        .take(most.saturating_sub(1))
        .chain(['…'])
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use pretty_assertions::assert_eq;
    use serde_json::json;

    fn chunk(kind: &str, text: &str) -> Value {
        json!({"sessionUpdate": kind, "content": {"type": "text", "text": text}})
    }

    fn text_of(updates: &[Value]) -> String {
        let mut dialogue = Dialogue::default();
        updates.iter().for_each(|update| dialogue.add(update));
        dialogue.text()
    }

    #[test]
    fn only_what_was_said_and_the_names_of_tool_calls_are_kept() {
        let text = text_of(&[
            chunk("user_message_chunk", "fix\nthe bug"),
            chunk("agent_thought_chunk", "hidden thought"),
            chunk("agent_message_chunk", "Look"),
            chunk("agent_message_chunk", "ing"),
            json!({"sessionUpdate": "tool_call", "toolCallId": "1", "title": "cargo test",
                "rawInput": {"command": "hidden input"}}),
            json!({"sessionUpdate": "tool_call_update", "toolCallId": "1", "status": "failed",
                "content": [{"type": "content", "content": {"type": "text", "text": "hidden output"}}]}),
            json!({"sessionUpdate": "tool_call", "toolCallId": "2", "title": "Read a.rs"}),
            json!({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "hidden helper"},
                "_meta": {"claudeCode": {"parentToolUseId": "2"}}}),
            chunk("agent_message_chunk", "Done"),
        ]);
        assert_eq!(
            text,
            "\n## User\n\nfix\nthe bug\n\n## Assistant\n\nLooking\n\n- Tool: cargo test (failed)\n- Tool: Read a.rs\n\n## Assistant\n\nDone\n"
        );
    }

    #[test]
    fn context_that_nobody_typed_is_left_out() {
        let notes = format!("{}old notes", sub_wire::acp::HANDOFF_INTRO);
        for context in [
            notes.as_str(),
            "I ran this command myself in /w:\nout",
            "<system-reminder>\nx</system-reminder>",
            "<environment_context>x",
        ] {
            assert_eq!(text_of(&[chunk("user_message_chunk", context)]), "");
        }
        assert!(text_of(&[chunk("user_message_chunk", "<div>why?</div>")]).contains("<div>"));
    }

    #[test]
    fn lines_with_a_secret_are_removed_but_talk_about_secrets_stays() {
        for line in [
            "OPENAI_API_KEY=abc",
            "password: hunter",
            "the password is hunter2",
            "Authorization Bearer abc",
            "https://me:pw@example.com",
            "0123456789abcdef0123456789abcdef",
            "密码：你好",
        ] {
            let text = text_of(&[chunk("user_message_chunk", &format!("a\n{line}\nb"))]);
            assert!(!text.contains(line) && text.contains(REMOVED), "{text}");
        }
        for line in ["the token expires too early", "rename the secret field"] {
            assert!(text_of(&[chunk("user_message_chunk", line)]).contains(line));
        }
        let key = "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\nafter";
        let text = text_of(&[chunk("agent_message_chunk", key)]);
        assert!(!text.contains("abc") && text.contains("after"), "{text}");
    }

    #[test]
    fn a_long_conversation_keeps_its_first_request_and_its_end() {
        let mut updates = vec![chunk("user_message_chunk", "the goal")];
        for n in 0..100 {
            updates.push(chunk("agent_message_chunk", &"测".repeat(9000)));
            updates.push(chunk("user_message_chunk", &format!("step {n}")));
        }
        let text = text_of(&updates);
        assert!(text.len() < TOTAL + 100, "{}", text.len());
        assert!(text.contains("the goal") && text.contains("step 99"));
        assert!(text.contains("left out") && !text.contains("step 1\n"));
    }
}
