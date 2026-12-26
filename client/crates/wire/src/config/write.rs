//! [`ClientConfig`] to TOML, byte for byte as the Go client writes it, so the
//! two can take turns without rewriting each other's file. One difference: an
//! empty `add_dirs` is left out, where Go may write `[]`.

use std::fmt::Write as _;

use super::{ClientConfig, LocalAgent, TuiConfig};

pub(super) fn client(config: &ClientConfig) -> String {
    let mut out = Output::default();
    out.string("server", &config.server);
    out.string("token", config.token.expose());
    out.string("default_agent", &config.default_agent);
    out.string("default_mode", &config.default_mode);
    out.string("keepalive", &config.keepalive);

    out.section("policy");
    out.string("shell", config.policy.shell.as_str());
    // Written even when empty: without the key the default paths are denied.
    out.strings("deny_paths", &config.policy.deny_paths);
    if !config.policy.add_dirs.is_empty() {
        out.strings("add_dirs", &config.policy.add_dirs);
    }

    out.section("tools");
    out.string("profile", &config.tools.profile);
    out.boolean("bridge_local_mcp", config.tools.bridge_local_mcp);

    out.section("project");
    let project = &config.project;
    out.boolean("sync_instructions", project.sync_instructions);
    out.boolean("sync_skills", project.sync_skills);
    out.boolean("sync_safe_settings", project.sync_safe_settings);
    out.boolean("run_local_hooks", project.run_local_hooks);

    out.section("transcript");
    out.boolean("mirror_local", config.transcript.mirror_local);
    out.boolean("rewrite_tool_names", config.transcript.rewrite_tool_names);
    if !config.transcript.key.is_empty() {
        out.string("key", config.transcript.key.expose());
    }

    out.section("terminal");
    out.string("predict", config.terminal.predict.as_str());

    if !config.local.agents.is_empty() {
        out.section("local");
        for agent in &config.local.agents {
            local_agent(&mut out, agent);
        }
    }
    if config.tui != TuiConfig::default() {
        out.section("tui");
        if let Some(notify) = config.tui.notify {
            out.boolean("notify", notify);
        }
        if let Some(theme) = config.tui.theme {
            out.string("theme", theme.as_str());
        }
        if let Some(layout) = config.tui.layout {
            out.string("layout", layout.as_str());
        }
    }
    out.text
}

fn local_agent(out: &mut Output, agent: &LocalAgent) {
    out.text.push_str("\n  [[local.agents]]\n");
    out.indent = "    ";
    out.string("id", &agent.id);
    if !agent.name.is_empty() {
        out.string("name", &agent.name);
    }
    if !agent.command.is_empty() {
        out.strings("command", &agent.command);
    }
    if !agent.translate.is_empty() {
        out.string("translate", &agent.translate);
    }
    if !agent.prompt.is_empty() {
        out.strings("prompt", &agent.prompt);
    }
    if agent.disabled {
        out.boolean("disabled", true);
    }
    if !agent.env.is_empty() {
        out.text.push_str("    [local.agents.env]\n");
        out.indent = "      ";
        for (name, value) in &agent.env {
            out.string(&key(name), value.expose());
        }
    }
}

#[derive(Default)]
struct Output {
    text: String,
    indent: &'static str,
}

impl Output {
    fn section(&mut self, name: &str) {
        let _ = write!(self.text, "\n[{name}]\n");
        self.indent = "  ";
    }

    fn line(&mut self, key: &str, value: &str) {
        let _ = writeln!(self.text, "{}{key} = {value}", self.indent);
    }

    fn string(&mut self, key: &str, value: &str) {
        self.line(key, &quote(value));
    }

    fn strings(&mut self, key: &str, values: &[String]) {
        let items: Vec<_> = values.iter().map(|v| quote(v)).collect();
        self.line(key, &format!("[{}]", items.join(", ")));
    }

    fn boolean(&mut self, key: &str, value: bool) {
        self.line(key, if value { "true" } else { "false" });
    }
}

fn key(name: &str) -> String {
    let plain = |b: u8| b.is_ascii_alphanumeric() || b == b'_' || b == b'-';
    if !name.is_empty() && name.bytes().all(plain) {
        name.to_owned()
    } else {
        quote(name)
    }
}

fn quote(text: &str) -> String {
    let mut out = String::with_capacity(text.len() + 2);
    out.push('"');
    for c in text.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\u{8}' => out.push_str("\\b"),
            '\t' => out.push_str("\\t"),
            '\n' => out.push_str("\\n"),
            '\u{c}' => out.push_str("\\f"),
            '\r' => out.push_str("\\r"),
            c if c.is_ascii_control() => {
                let _ = write!(out, "\\u{:04x}", u32::from(c));
            }
            c => out.push(c),
        }
    }
    out.push('"');
    out
}
