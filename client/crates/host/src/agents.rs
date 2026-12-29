//! The agents Local Host can start (spec §13.10).

use std::collections::BTreeMap;
use std::path::PathBuf;
use std::sync::Arc;

use serde::Serialize;
use sub_wire::Secret;
use sub_wire::config::LocalConfig;

/// Marks agents the Host runs on this machine.
pub const SOURCE_LOCAL: &str = "local";

/// Finds a program; tests replace it.
pub type Look = Arc<dyn Fn(&str) -> Option<PathBuf> + Send + Sync>;

/// One agent. No `Debug`: its environment may hold keys.
#[derive(Clone)]
pub struct Agent {
    /// The public id, `local:<name>`.
    pub id: String,
    pub name: String,
    pub source: String,
    pub harness: String,
    pub command: Vec<String>,
    pub env: BTreeMap<String, Secret>,
    pub translate: String,
    pub prompt: PromptCaps,
    pub available: bool,
    /// Why the agent is unavailable.
    pub reason: String,
}

/// The prompt contents an agent accepts beyond text.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PromptCaps {
    pub image: bool,
    pub audio: bool,
    pub embedded_context: bool,
}

impl Agent {
    fn new(id: &str, name: &str, harness: &str) -> Self {
        Self {
            id: format!("local:{id}"),
            name: name.into(),
            source: SOURCE_LOCAL.into(),
            harness: harness.into(),
            command: Vec::new(),
            env: BTreeMap::new(),
            translate: String::new(),
            prompt: PromptCaps::default(),
            available: false,
            reason: String::new(),
        }
    }
}

fn path_text(p: PathBuf) -> String {
    p.to_string_lossy().into_owned()
}

/// The built-in agents, then `[[local.agents]]`, where an entry
/// with a built-in id replaces it. Every agent is listed, sorted by id;
/// `available` says whether its program was found.
pub fn local_agents(cfg: &LocalConfig, look: &Look) -> Vec<Agent> {
    let mut by_id = BTreeMap::new();
    by_id.insert("claude".to_string(), claude(look));
    by_id.insert("codex".to_string(), codex(look));
    by_id.insert("agy".to_string(), agy(look));
    by_id.insert("opencode".to_string(), opencode(look));
    for (id, name, program) in [("pi", "pi", "pi-acp"), ("omp", "oh-my-pi", "omp")] {
        let mut a = Agent::new(id, name, id);
        a.prompt = PromptCaps {
            image: true,
            embedded_context: true,
            audio: false,
        };
        if let Some(path) = look(program) {
            a.command.push(path_text(path));
            if id == "omp" {
                a.command.push("acp".into());
                a.available = true;
            } else if let Some(pi) = look("pi") {
                a.env
                    .insert("PI_ACP_PI_COMMAND".into(), Secret::new(path_text(pi)));
                a.env
                    .insert("PI_ACP_ENABLE_EMBEDDED_CONTEXT".into(), Secret::new("true"));
                a.available = true;
            } else {
                a.reason = "pi is not installed".into();
            }
        } else {
            a.reason = format!("{program} is not installed");
        }
        by_id.insert(id.into(), a);
    }
    for c in &cfg.agents {
        let mut a = Agent::new(&c.id, &c.name, &c.id);
        a.command = c.command.clone();
        a.env = c.env.clone();
        a.translate = c.translate.clone();
        if let Some(built) = by_id.get(&c.id) {
            a.harness = built.harness.clone();
            if a.name.is_empty() {
                a.name = built.name.clone();
            }
        }
        if a.name.is_empty() {
            a.name = c.id.clone();
        }
        for p in &c.prompt {
            match p.as_str() {
                "image" => a.prompt.image = true,
                "audio" => a.prompt.audio = true,
                "embedded_context" => a.prompt.embedded_context = true,
                _ => {}
            }
        }
        if c.disabled {
            a.reason = "disabled in config.toml".into();
        } else if let Some(program) = a.command.first().cloned() {
            match look(&program) {
                Some(found) => {
                    a.command[0] = path_text(found);
                    a.available = true;
                }
                None => a.reason = format!("{program} is not installed"),
            }
        } else {
            a.reason = "no command configured".into();
        }
        by_id.insert(c.id.clone(), a);
    }
    let mut out: Vec<_> = by_id.into_values().collect();
    out.sort_by(|a, b| a.id.cmp(&b.id));
    out
}

/// claude-agent-acp drives the user's own claude through the Agent SDK.
fn claude(look: &Look) -> Agent {
    let mut a = Agent::new("claude", "Claude Code", "claude");
    a.prompt = PromptCaps {
        image: true,
        audio: false,
        embedded_context: true,
    };
    let Some(acp) = look("claude-agent-acp") else {
        a.reason = "claude-agent-acp is not installed: npm install -g @agentclientprotocol/claude-agent-acp".into();
        return a;
    };
    a.command = vec![path_text(acp)];
    if let Some(claude) = look("claude") {
        let claude = Secret::new(path_text(claude));
        a.env.insert("CLAUDE_CODE_EXECUTABLE".into(), claude);
    }
    a.available = true;
    a
}

/// `codex app-server` behind the ACP translation.
fn codex(look: &Look) -> Agent {
    let mut a = Agent::new("codex", "Codex", "codex");
    a.translate = "codex".into();
    a.prompt = PromptCaps {
        image: true,
        audio: false,
        embedded_context: true,
    };
    let Some(codex) = look("codex") else {
        a.reason = "codex is not installed: npm install -g @openai/codex".into();
        return a;
    };
    a.command = vec![path_text(codex), "app-server".into()];
    a.available = true;
    a
}

/// `opencode acp`, with what its ACP leaves out filled in.
fn opencode(look: &Look) -> Agent {
    let mut a = Agent::new("opencode", "opencode", "opencode");
    a.translate = "opencode".into();
    a.prompt = PromptCaps {
        image: true,
        audio: false,
        embedded_context: true,
    };
    let Some(opencode) = look("opencode") else {
        a.reason = "opencode is not installed: npm install -g opencode-ai".into();
        return a;
    };
    a.command = vec![path_text(opencode), "acp".into()];
    a.available = true;
    a
}

/// Antigravity CLI is an ACP server itself: `agy acp`.
fn agy(look: &Look) -> Agent {
    let mut a = Agent::new("agy", "Antigravity", "agy");
    a.prompt = PromptCaps {
        image: true,
        audio: true,
        embedded_context: true,
    };
    let Some(agy) = look("agy") else {
        a.reason = "agy is not installed: https://antigravity.google/docs/install?tab=cli".into();
        return a;
    };
    a.command = vec![path_text(agy), "acp".into()];
    a.available = true;
    a
}

/// The agent with a public id or a bare name.
pub fn find_agent<'a>(agents: &'a [Agent], id: &str) -> Option<&'a Agent> {
    agents
        .iter()
        .find(|a| a.id == id || a.id == format!("local:{id}"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use sub_wire::config::LocalAgent;

    #[test]
    fn an_installed_agy_runs_as_its_own_acp_server() {
        let look: Look = Arc::new(|name| (name == "agy").then(|| "/opt/agy".into()));
        let agents = local_agents(&LocalConfig::default(), &look);
        let agy = find_agent(&agents, "agy").unwrap();
        assert!(agy.available, "{}", agy.reason);
        assert_eq!(agy.command, ["/opt/agy", "acp"]);
        assert_eq!(
            (agy.id.as_str(), agy.harness.as_str()),
            ("local:agy", "agy")
        );
        assert!(agy.translate.is_empty() && agy.env.is_empty());

        let none: Look = Arc::new(|_| None);
        let agents = local_agents(&LocalConfig::default(), &none);
        let agy = find_agent(&agents, "agy").unwrap();
        assert!(!agy.available && agy.reason.contains("agy is not installed"));
    }

    #[test]
    fn config_entries_replace_built_ins_and_say_why_they_cannot_run() {
        let look: Look =
            Arc::new(|name| (name == "codex" || name == "/bin/mock").then(|| name.into()));
        let entry = |id: &str, command: &[&str], disabled| LocalAgent {
            id: id.into(),
            command: command.iter().map(|c| c.to_string()).collect(),
            disabled,
            ..LocalAgent::default()
        };
        let cfg = LocalConfig {
            agents: vec![
                entry("claude", &["/bin/mock"], false),
                entry("off", &["/bin/mock"], true),
                entry("none", &[], false),
                entry("gone", &["gone"], false),
            ],
        };
        let agents = local_agents(&cfg, &look);
        let ids: Vec<_> = agents.iter().map(|a| a.id.as_str()).collect();
        assert_eq!(
            ids,
            [
                "local:agy",
                "local:claude",
                "local:codex",
                "local:gone",
                "local:none",
                "local:off",
                "local:omp",
                "local:opencode",
                "local:pi"
            ]
        );
        let claude = find_agent(&agents, "claude").unwrap();
        assert!(claude.available);
        assert_eq!(
            (claude.name.as_str(), claude.harness.as_str()),
            ("Claude Code", "claude")
        );
        let codex = find_agent(&agents, "local:codex").unwrap();
        assert_eq!(codex.command, ["codex", "app-server"]);
        assert_eq!(codex.translate, "codex");
        let reasons: Vec<_> = agents[3..6].iter().map(|a| a.reason.as_str()).collect();
        assert_eq!(
            reasons,
            [
                "gone is not installed",
                "no command configured",
                "disabled in config.toml"
            ]
        );
        let none: Look = Arc::new(|_| None);
        let agents = local_agents(&LocalConfig::default(), &none);
        assert!(
            agents[1]
                .reason
                .contains("npm install -g @agentclientprotocol/claude-agent-acp")
        );
        assert!(agents[2].reason.contains("npm install -g @openai/codex"));
        assert!(agents[4].reason.contains("npm install -g opencode-ai"));
        let some: Look = Arc::new(|name| (name == "opencode").then(|| name.into()));
        let agents = local_agents(&LocalConfig::default(), &some);
        let opencode = find_agent(&agents, "opencode").unwrap();
        assert!(opencode.available);
        assert_eq!(opencode.command, ["opencode", "acp"]);
        assert_eq!(opencode.translate, "opencode");
    }
}
