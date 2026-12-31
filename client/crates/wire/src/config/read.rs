//! TOML to [`ClientConfig`]. Written by hand rather than with serde, whose
//! errors quote the line at fault, which may hold the token.

use std::collections::BTreeMap;

use toml::Spanned;
use toml::de::{DeTable, DeValue};

use super::{ClientConfig, ConfigError, LocalAgent, LocalConfig};
use crate::fold::same_key;
use crate::secret::Secret;

pub(super) fn client(text: &str) -> Result<ClientConfig, ConfigError> {
    let root = DeTable::parse(text).map_err(|e| ConfigError::Syntax {
        line: line_of(text, e.span().map_or(0, |s| s.start)),
        message: e.message().to_owned(),
    })?;
    let mut unknown = Unknown::default();
    let mut config = ClientConfig::default();
    read_root(root.get_ref(), &mut config, &mut unknown)?;
    unknown.check()?;
    config.validate()?;
    Ok(config)
}

fn line_of(text: &str, at: usize) -> usize {
    1 + text.bytes().take(at).filter(|b| *b == b'\n').count()
}

fn read_root(
    root: &DeTable<'_>,
    config: &mut ClientConfig,
    unknown: &mut Unknown,
) -> Result<(), ConfigError> {
    let mut top = Section::new(root, "");
    top.string("server", &mut config.server)?;
    top.secret("token", &mut config.token)?;
    top.string("default_agent", &mut config.default_agent)?;
    top.string("default_mode", &mut config.default_mode)?;
    top.string("keepalive", &mut config.keepalive)?;

    if let Some(mut s) = top.section("policy")? {
        let mut word = String::new();
        if s.string("shell", &mut word)? {
            config.policy.shell = word.parse()?;
        }
        s.strings("deny_paths", &mut config.policy.deny_paths)?;
        s.strings("add_dirs", &mut config.policy.add_dirs)?;
        // Keys of the retired approval prompt: files written before the
        // harness took over still load. Not written back.
        s.string("mode", &mut String::new())?;
        s.boolean("accept_edits_in_cwd", &mut false)?;
        s.strings("allow_prefixes", &mut Vec::new())?;
        unknown.add(s);
    }
    if let Some(mut s) = top.section("tools")? {
        s.string("profile", &mut config.tools.profile)?;
        // Never did anything; accepted so older files load. Not written back.
        s.boolean("bridge_local_mcp", &mut false)?;
        unknown.add(s);
    }
    if let Some(mut s) = top.section("project")? {
        let project = &mut config.project;
        s.boolean("sync_instructions", &mut project.sync_instructions)?;
        s.boolean("sync_skills", &mut project.sync_skills)?;
        s.boolean("sync_safe_settings", &mut project.sync_safe_settings)?;
        // As bridge_local_mcp.
        s.boolean("run_local_hooks", &mut false)?;
        unknown.add(s);
    }
    if let Some(mut s) = top.section("transcript")? {
        let transcript = &mut config.transcript;
        s.boolean("mirror_local", &mut transcript.mirror_local)?;
        s.boolean("rewrite_tool_names", &mut transcript.rewrite_tool_names)?;
        s.boolean("sync", &mut transcript.sync)?;
        // Until 0.3 the archive's key itself; now the server keeps it.
        s.secret("key", &mut Secret::default())?;
        unknown.add(s);
    }
    if let Some(mut s) = top.section("terminal")? {
        let mut word = String::new();
        if s.string("predict", &mut word)? {
            config.terminal.predict = word.parse()?;
        }
        unknown.add(s);
    }
    if let Some(mut s) = top.section("local")? {
        config.local = read_local(&mut s, unknown)?;
        unknown.add(s);
    }
    if let Some(mut s) = top.section("tui")? {
        let mut theme = String::new();
        if s.string("theme", &mut theme)? {
            config.tui.theme = Some(theme.parse()?);
        }
        let mut layout = String::new();
        if s.string("layout", &mut layout)? {
            config.tui.layout = Some(layout.parse()?);
        }
        let mut notify = false;
        if s.boolean("notify", &mut notify)? {
            config.tui.notify = Some(notify);
        }
        let mut auto_update = false;
        if s.boolean("auto_update", &mut auto_update)? {
            config.tui.auto_update = Some(auto_update);
        }
        unknown.add(s);
    }
    unknown.add(top);
    Ok(())
}

fn read_local(
    local: &mut Section<'_, '_>,
    unknown: &mut Unknown,
) -> Result<LocalConfig, ConfigError> {
    let mut agents = Vec::new();
    for mut s in local.sections("agents")? {
        let mut agent = LocalAgent::default();
        s.string("id", &mut agent.id)?;
        s.string("name", &mut agent.name)?;
        s.strings("command", &mut agent.command)?;
        s.secrets("env", &mut agent.env)?;
        s.string("translate", &mut agent.translate)?;
        s.strings("prompt", &mut agent.prompt)?;
        s.boolean("disabled", &mut agent.disabled)?;
        unknown.add(s);
        agents.push(agent);
    }
    Ok(LocalConfig { agents })
}

/// Keys no reader asked for. A misspelt security setting must not silently
/// leave its default in force.
#[derive(Default)]
struct Unknown(Vec<(usize, String)>);

impl Unknown {
    fn add(&mut self, section: Section<'_, '_>) {
        for (key, _) in &section.entries {
            let path = section.path_of(key.get_ref());
            self.0.push((key.span().start, path));
        }
    }

    fn check(mut self) -> Result<(), ConfigError> {
        if self.0.is_empty() {
            return Ok(());
        }
        self.0.sort();
        let keys: Vec<_> = self.0.into_iter().map(|(_, key)| key).collect();
        Err(ConfigError::UnknownKeys(keys.join(", ")))
    }
}

type Entry<'t, 'i> = (
    &'t Spanned<toml::de::DeString<'i>>,
    &'t Spanned<DeValue<'i>>,
);

/// A table being read: each read takes its key out, and what stays is
/// unknown. Absent keys leave their setting alone.
struct Section<'t, 'i> {
    path: String,
    entries: Vec<Entry<'t, 'i>>,
}

impl<'t, 'i> Section<'t, 'i> {
    fn new(table: &'t DeTable<'i>, path: &str) -> Self {
        Self {
            path: path.to_owned(),
            entries: table.iter().collect(),
        }
    }

    fn path_of(&self, key: &str) -> String {
        // Debug quoting keeps control characters off the terminal.
        let plain = |b: u8| b.is_ascii_alphanumeric() || b == b'_' || b == b'-';
        let key = if !key.is_empty() && key.bytes().all(plain) {
            key.to_owned()
        } else {
            format!("{key:?}")
        };
        if self.path.is_empty() {
            key
        } else {
            format!("{}.{key}", self.path)
        }
    }

    fn take(&mut self, name: &str) -> Result<Option<&'t DeValue<'i>>, ConfigError> {
        let (mut found, rest): (Vec<_>, Vec<_>) = std::mem::take(&mut self.entries)
            .into_iter()
            .partition(|(key, _)| same_key(name, key.get_ref()));
        self.entries = rest;
        if found.len() > 1 {
            return Err(ConfigError::Invalid(format!(
                "{} is set twice, in different case",
                self.path_of(name)
            )));
        }
        Ok(found.pop().map(|(_, value)| value.get_ref()))
    }

    fn wrong(&self, name: &str, want: &str) -> ConfigError {
        ConfigError::Invalid(format!("{}: want {want}", self.path_of(name)))
    }

    /// Says whether the key was there.
    fn string(&mut self, name: &str, to: &mut String) -> Result<bool, ConfigError> {
        match self.take(name)? {
            None => Ok(false),
            Some(DeValue::String(s)) => {
                *to = s.to_string();
                Ok(true)
            }
            Some(_) => Err(self.wrong(name, "a string")),
        }
    }

    fn secret(&mut self, name: &str, to: &mut Secret) -> Result<(), ConfigError> {
        let mut text = String::new();
        if self.string(name, &mut text)? {
            *to = Secret::new(text);
        }
        Ok(())
    }

    fn boolean(&mut self, name: &str, to: &mut bool) -> Result<bool, ConfigError> {
        match self.take(name)? {
            None => Ok(false),
            Some(DeValue::Boolean(b)) => {
                *to = *b;
                Ok(true)
            }
            Some(_) => Err(self.wrong(name, "true or false")),
        }
    }

    fn strings(&mut self, name: &str, to: &mut Vec<String>) -> Result<(), ConfigError> {
        let wrong = self.wrong(name, "a list of strings");
        match self.take(name)? {
            None => Ok(()),
            Some(DeValue::Array(items)) => {
                *to = items
                    .iter()
                    .map(|item| match item.get_ref() {
                        DeValue::String(s) => Some(s.to_string()),
                        _ => None,
                    })
                    .collect::<Option<_>>()
                    .ok_or(wrong)?;
                Ok(())
            }
            Some(_) => Err(wrong),
        }
    }

    fn secrets(
        &mut self,
        name: &str,
        to: &mut BTreeMap<String, Secret>,
    ) -> Result<(), ConfigError> {
        let wrong = self.wrong(name, "a table of strings");
        match self.take(name)? {
            None => Ok(()),
            Some(DeValue::Table(table)) => {
                *to = table
                    .iter()
                    .map(|(key, value)| match value.get_ref() {
                        DeValue::String(s) => {
                            Some((key.get_ref().to_string(), Secret::new(s.to_string())))
                        }
                        _ => None,
                    })
                    .collect::<Option<_>>()
                    .ok_or(wrong)?;
                Ok(())
            }
            Some(_) => Err(wrong),
        }
    }

    fn section(&mut self, name: &str) -> Result<Option<Section<'t, 'i>>, ConfigError> {
        match self.take(name)? {
            None => Ok(None),
            Some(DeValue::Table(table)) => Ok(Some(Section::new(table, &self.path_of(name)))),
            Some(_) => Err(self.wrong(name, "a table")),
        }
    }

    fn sections(&mut self, name: &str) -> Result<Vec<Section<'t, 'i>>, ConfigError> {
        let wrong = self.wrong(name, "a list of tables");
        let path = self.path_of(name);
        match self.take(name)? {
            None => Ok(Vec::new()),
            Some(DeValue::Array(items)) => items
                .iter()
                .map(|item| match item.get_ref() {
                    DeValue::Table(table) => Some(Section::new(table, &path)),
                    _ => None,
                })
                .collect::<Option<_>>()
                .ok_or(wrong),
            Some(_) => Err(wrong),
        }
    }
}
