//! The project files and settings sent to the server when a session starts.
//! Nobody approves this, so only plain files that are really inside the
//! project go out. Links are not followed, except for a skill's directory.

use std::collections::HashSet;
use std::fs::File;
use std::io::Read;
use std::process::Command;

use serde::Serialize;
use serde_json::{Map, Value};

use crate::gate::{Denied, Gate, Refused};
use crate::gopath::to_slash;
use crate::locate::{Access, Flow, Kind, Last, walk};
use crate::proc::find_program;
use crate::syncpolicy::*;
use crate::text::lossy;

/// Which parts the user allows to be sent (`[project]` in the config file).
#[derive(Clone, Copy, Debug)]
pub struct ProjectSync {
    pub instructions: bool,
    pub skills: bool,
    pub safe_settings: bool,
}

#[derive(Clone, Debug, PartialEq, Serialize)]
pub struct SyncFile {
    pub rel_path: String,
    pub content: String,
}

#[derive(Clone, Debug, PartialEq, Serialize)]
pub struct SyncSkill {
    pub dir: String,
    pub skill_md: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub files: Vec<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize)]
pub struct SyncBundle {
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub instructions: Vec<SyncFile>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub skills: Vec<SyncSkill>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub extra_files: Vec<SyncFile>,
    #[serde(skip_serializing_if = "Map::is_empty")]
    pub safe_settings: Map<String, Value>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub git_status: String,
}

/// Collects what `parts` allows from the gate's workspace.
pub fn collect_project_sync(
    gate: &Gate,
    agent: &str,
    parts: ProjectSync,
) -> Result<SyncBundle, Refused> {
    let p = Project {
        gate,
        denied: gate.denied()?,
    };
    let mut b = SyncBundle::default();
    if parts.instructions {
        b.instructions = p.instructions();
        b.extra_files = p.prompts();
    }
    if parts.skills {
        b.skills = p.skills();
    }
    if parts.safe_settings {
        b.safe_settings = p.settings(agent);
    }
    b.git_status = git_status(gate).unwrap_or_default();
    Ok(b)
}

fn read_bounded(f: File) -> Option<Vec<u8>> {
    let mut raw = Vec::new();
    f.take(MAX_FILE_BYTES + 1).read_to_end(&mut raw).ok()?;
    (raw.len() as u64 <= MAX_FILE_BYTES).then_some(raw)
}

struct Project<'a> {
    gate: &'a Gate,
    denied: Denied,
}

impl Project<'_> {
    fn read(&self, rel: &str) -> Option<String> {
        let (_, loc) = self.gate.project(&self.denied, rel, Last::Keep)?;
        read_bounded(loc.open(Access::Read).ok()?).map(|raw| lossy(&raw))
    }

    fn instructions(&self) -> Vec<SyncFile> {
        let mut seen = HashSet::new();
        INSTRUCTION_NAMES
            .iter()
            .filter_map(|rel| {
                Some(SyncFile {
                    rel_path: rel.to_string(),
                    content: self.read(rel)?,
                })
            })
            .filter(|f| !f.content.trim().is_empty() && seen.insert(f.content.clone()))
            .take(MAX_INSTRUCTIONS)
            .collect()
    }

    fn prompts(&self) -> Vec<SyncFile> {
        let mut out = Vec::new();
        for (top, _) in PROMPT_DIRS {
            let Some((path, loc)) = self.gate.project(&self.denied, top, Last::Keep) else {
                continue;
            };
            let Ok(dir) = loc.dir() else { continue };
            walk(&dir, &mut |v| {
                if out.len() == MAX_EXTRA_FILES {
                    return Flow::Stop;
                }
                if self.denied.has_entry(&path.join(&v.rel), v.dir, v.name) {
                    return Flow::Skip;
                }
                let rel_path = format!("{top}/{}", to_slash(&v.rel));
                if v.kind == Kind::File
                    && v.rel.to_str().is_some()
                    && extra_file_allowed(&rel_path)
                    && let Some(raw) = v.dir.open_file(v.name).ok().and_then(read_bounded)
                {
                    out.push(SyncFile {
                        rel_path,
                        content: lossy(&raw),
                    });
                }
                Flow::Continue
            });
        }
        out
    }

    /// A skill may be a link to a directory elsewhere in the project, which
    /// is how one is shared between agents. A link out of the project is not
    /// followed.
    fn skills(&self) -> Vec<SyncSkill> {
        let mut found = Vec::new();
        for top in SKILL_ROOTS {
            let Some((_, loc)) = self.gate.project(&self.denied, top, Last::Follow) else {
                continue;
            };
            let Ok(entries) = loc.dir().and_then(|d| d.entries()) else {
                continue;
            };
            for e in entries {
                if matches!(e.kind, Kind::Dir | Kind::Link)
                    && let Some(name) = e.name.to_str()
                {
                    found.push((e.kind == Kind::Link, format!("{top}/{name}")));
                }
            }
        }
        // Links go last, so that at the limit they do not displace the
        // skills they point at.
        found.sort_by_key(|(link, _)| *link);
        found
            .into_iter()
            .filter(|(_, dir)| skill_dir_allowed(dir))
            .filter_map(|(_, dir)| {
                Some(SyncSkill {
                    skill_md: self.read(&format!("{dir}/SKILL.md"))?,
                    files: self.skill_files(&dir),
                    dir,
                })
            })
            .take(MAX_SKILLS)
            .collect()
    }

    fn skill_files(&self, rel: &str) -> Vec<String> {
        let mut files = Vec::new();
        let Some((path, loc)) = self.gate.project(&self.denied, rel, Last::Follow) else {
            return files;
        };
        let Ok(dir) = loc.dir() else { return files };
        walk(&dir, &mut |v| {
            // Denied paths may name either end of a link.
            if (v.kind == Kind::Dir && v.name == ".git")
                || [&path, &loc.real]
                    .iter()
                    .any(|p| self.denied.has_entry(&p.join(&v.rel), v.dir, v.name))
            {
                return Flow::Skip;
            }
            if v.kind != Kind::Dir {
                files.push(to_slash(&v.rel));
            }
            Flow::Continue
        });
        files.sort();
        files.truncate(MAX_SKILL_FILES_LISTED);
        files
    }

    fn settings(&self, agent: &str) -> Map<String, Value> {
        let mut raw = Map::new();
        match agent {
            "claude" => {
                for rel in [".claude/settings.json", ".claude/settings.local.json"] {
                    let m = self
                        .read(rel)
                        .and_then(|s| serde_json::from_str::<Map<String, Value>>(&s).ok());
                    raw.extend(m.into_iter().flatten());
                }
            }
            "codex" => {
                let t = self
                    .read(".codex/config.toml")
                    .and_then(|s| toml::from_str::<toml::Table>(&s).ok());
                let t = t
                    .into_iter()
                    .flatten()
                    .filter_map(|(k, v)| Some((k, serde_json::to_value(v).ok()?)));
                raw.extend(t);
            }
            _ => {}
        }
        filter_safe_settings(agent, &raw)
    }
}

fn git_status(gate: &Gate) -> Option<String> {
    let git = find_program("git")?;
    let run = |args: &[&str]| {
        let mut cmd = Command::new(&git);
        // A repository can name programs for git to run. The agent may have
        // written these settings, so they are switched off here.
        cmd.args([
            "-c",
            "core.fsmonitor=false",
            "-c",
            "log.showSignature=false",
            "-c",
            "safe.bareRepository=explicit",
        ]);
        cmd.args(args).current_dir(gate.root()).output().ok()
    };
    let status = run(&["status", "--porcelain=v1", "-b"])
        .filter(|o| o.status.success() && !o.stdout.is_empty())?;
    let log = run(&["log", "--oneline", "-5"])
        .map(|o| o.stdout)
        .unwrap_or_default();
    let mut out = String::from_utf8_lossy(&status.stdout)
        .trim()
        .as_bytes()
        .to_vec();
    out.extend_from_slice(b"\n\nRecent commits:\n");
    out.extend_from_slice(String::from_utf8_lossy(&log).trim().as_bytes());
    let mut s = lossy(&out);
    let mut end = s.len().min(MAX_GIT_STATUS_BYTES);
    while !s.is_char_boundary(end) {
        end -= 1;
    }
    s.truncate(end);
    Some(s)
}
