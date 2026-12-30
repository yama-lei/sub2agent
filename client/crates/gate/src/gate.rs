use std::ffi::OsStr;
use std::path::{Path, PathBuf};
use std::str::FromStr;

use crate::gopath::clean;
use crate::locate::{Dir, FileId, Kind, Last, Located, locate};
use crate::text::reason;
use crate::winpath::{plain, refuse_windows_path, same_or_below};

/// Whether the agent may run commands. There is no default and no "other":
/// a setting that cannot be read is an error, not a permission.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Shell {
    Allow,
    Deny,
}

impl FromStr for Shell {
    type Err = Refused;

    fn from_str(s: &str) -> Result<Self, Refused> {
        match s {
            "allow" => Ok(Shell::Allow),
            "deny" => Ok(Shell::Deny),
            _ => Err(Refused(format!(
                "[policy] shell = {s:?}: want \"allow\" or \"deny\""
            ))),
        }
    }
}

/// The user's settings. Paths are absolute, start with `~/`, or are relative
/// to the workspace.
#[derive(Clone, Debug)]
pub struct Policy {
    pub shell: Shell,
    /// Never read, written or searched.
    pub deny_paths: Vec<String>,
    /// May be written besides the workspace.
    pub add_dirs: Vec<String>,
}

/// Why something was not done, in words for the agent.
#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
#[error("{0}")]
pub struct Refused(pub(crate) String);

impl Refused {
    fn sensitive(path: &Path) -> Self {
        Refused(format!(
            "denied by local policy: sensitive path {}",
            path.display()
        ))
    }

    fn outside(path: &Path) -> Self {
        Refused(format!(
            "denied by local policy: write outside workspace ({})",
            path.display()
        ))
    }

    fn unverified(path: &Path, why: &str) -> Self {
        Refused(format!(
            "denied by local policy: cannot verify {} ({why})",
            path.display()
        ))
    }
}

/// Whether `target` is `root` or below it, by text alone. A relative target
/// is taken from `root`, which must be absolute.
pub fn inside_dir(root: &Path, target: &Path) -> bool {
    root.is_absolute() && clean(&root.join(target)).starts_with(clean(root))
}

const SENSITIVE: [&str; 4] = [".ssh", ".aws", ".gnupg", ".config/sub2agent"];

/// Whether `target` is in one of the credential stores below `home`, by text
/// alone and without regard to letter case.
pub fn sensitive_path(home: &Path, target: &Path) -> bool {
    SENSITIVE
        .iter()
        .any(|d| same_or_below(&home.join(d), &clean(target)))
}

/// The most folders one write may create, as in the Go client.
const MAX_MISSING: usize = 40;

/// What must not be touched, looked up once per call.
pub(crate) struct Denied {
    paths: Vec<PathBuf>,
    ids: Vec<FileId>,
}

impl Denied {
    fn add(&mut self, path: PathBuf) {
        // What cannot be followed still counts as it is written.
        if let Ok(loc) = locate(&path, Last::Follow) {
            self.ids.extend(loc.id());
            self.paths.push(loc.real);
        }
        self.paths.push(path);
    }

    fn has_path(&self, p: &Path) -> bool {
        self.paths.iter().any(|d| same_or_below(d, p))
    }

    pub fn has(&self, written: &Path, loc: &Located) -> bool {
        self.has_path(written)
            || self.has_path(&loc.real)
            || self.ids.iter().any(|id| loc.is_within(id))
            || process_secrets(&loc.real)
    }

    /// The same for an entry found in a directory that is itself allowed.
    pub fn has_entry(&self, path: &Path, dir: &Dir, name: &OsStr) -> bool {
        self.has_path(path)
            || dir.id_of(name).is_some_and(|id| self.ids.contains(&id))
            || process_secrets(path)
    }
}

/// `/proc/<pid>/environ` holds the tokens in the environment of this and
/// every other program of the user.
fn process_secrets(p: &Path) -> bool {
    cfg!(target_os = "linux") && p.starts_with("/proc") && p.ends_with("environ")
}

/// Decides which local paths the agent may read and write.
pub struct Gate {
    root: PathBuf,
    home: Option<PathBuf>,
    policy: Policy,
    confined: bool,
}

impl Gate {
    /// `root` is the workspace and must be absolute. Without a `home` every
    /// path is refused, since the credential stores cannot be found.
    pub fn new(root: &Path, home: Option<&Path>, policy: Policy) -> Result<Gate, Refused> {
        if !root.is_absolute() {
            return Err(Refused(format!(
                "the workspace path {} is not absolute",
                root.display()
            )));
        }
        let home = home.filter(|h| h.is_absolute()).map(|h| clean(&plain(h)));
        Ok(Gate {
            root: clean(&plain(root)),
            home,
            policy,
            confined: false,
        })
    }

    /// Reading is held to the workspace too, as writing always is.
    pub(crate) fn confine(&mut self) {
        self.confined = true;
    }

    pub fn root(&self) -> &Path {
        &self.root
    }

    pub fn policy(&self) -> &Policy {
        &self.policy
    }

    /// Refuses when the agent may not read `path`; gives the full path.
    pub fn check_read(&self, path: &str) -> Result<PathBuf, Refused> {
        let target = self.resolve(path)?;
        self.read(&target)?;
        Ok(target)
    }

    /// Refuses when the agent may not write `path`; gives the full path.
    pub fn check_write(&self, path: &str) -> Result<PathBuf, Refused> {
        let target = self.resolve(path)?;
        self.write(&target, Last::Follow)?;
        Ok(target)
    }

    fn home(&self) -> Result<&Path, Refused> {
        self.home.as_deref().ok_or_else(|| {
            Refused("denied by local policy: the home directory is unknown, so credentials cannot be protected".into())
        })
    }

    /// The full path the agent means by `p`.
    pub(crate) fn resolve(&self, p: &str) -> Result<PathBuf, Refused> {
        if cfg!(windows)
            && let Some(why) = self.windows_spelling(p)
        {
            return Err(Refused::unverified(Path::new(p), why));
        }
        self.expand(p)
    }

    fn expand(&self, p: &str) -> Result<PathBuf, Refused> {
        if p == "~" {
            return Ok(self.home()?.to_path_buf());
        }
        if let Some(rest) = p.strip_prefix("~/").or_else(|| p.strip_prefix("~\\")) {
            return Ok(clean(&self.home()?.join(rest.trim_start_matches('/'))));
        }
        Ok(clean(&self.root.join(p)))
    }

    fn windows_spelling(&self, p: &str) -> Option<&'static str> {
        // A workspace on a network drive is the user's own choice.
        for dir in self
            .writable()
            .iter()
            .filter_map(|d| d.to_str())
            .filter(|d| d.starts_with("\\\\"))
        {
            if let (Some(start), Some(rest)) = (p.get(..dir.len()), p.get(dir.len()..))
                && start.eq_ignore_ascii_case(dir)
                && (rest.is_empty() || rest.starts_with(['\\', '/']))
            {
                return refuse_windows_path(rest.get(1..).unwrap_or(""));
            }
        }
        refuse_windows_path(p)
    }

    /// The workspace and the added directories, as written.
    fn writable(&self) -> Vec<PathBuf> {
        let added = self.policy.add_dirs.iter().filter(|d| !d.is_empty());
        let added = added.filter_map(|d| self.expand(d).ok());
        std::iter::once(self.root.clone()).chain(added).collect()
    }

    pub(crate) fn denied(&self) -> Result<Denied, Refused> {
        let home = self.home()?;
        let mut d = Denied {
            paths: Vec::new(),
            ids: Vec::new(),
        };
        let real_home = locate(home, Last::Follow)
            .ok()
            .map(|l| l.real)
            .filter(|r| r != home);
        for h in std::iter::once(home).chain(real_home.as_deref()) {
            for s in SENSITIVE {
                d.add(h.join(s));
            }
        }
        for p in self.policy.deny_paths.iter().filter(|p| !p.is_empty()) {
            d.add(self.expand(p)?);
        }
        Ok(d)
    }

    fn find(&self, target: &Path, last: Last) -> Result<Located, Refused> {
        let loc = locate(target, last).map_err(|e| Refused::unverified(target, &reason(&e)))?;
        if self.denied()?.has(target, &loc) {
            return Err(Refused::sensitive(target));
        }
        if loc.missing() > MAX_MISSING {
            let why = "too many of its folders do not exist";
            return Err(Refused::unverified(target, why));
        }
        Ok(loc)
    }

    /// Where `target` leads, if the agent may read there.
    pub(crate) fn read(&self, target: &Path) -> Result<Located, Refused> {
        let loc = self.find(target, Last::Follow)?;
        if self.confined && !self.holds(target, &loc) {
            return Err(Refused(format!(
                "denied by local policy: {} is outside the shared folder",
                target.display()
            )));
        }
        Ok(loc)
    }

    /// Whether `target` is below the workspace or an added directory, both
    /// as written and in reality.
    fn holds(&self, target: &Path, loc: &Located) -> bool {
        self.writable().iter().any(|dir| {
            target.starts_with(dir)
                && locate(dir, Last::Follow).is_ok_and(|root| match root.id() {
                    Some(id) => root.kind == Kind::Dir && loc.is_within(&id),
                    None => loc.real.starts_with(&root.real),
                })
        })
    }

    /// Where `target` leads, if the agent may write there: below the
    /// workspace or an added directory, both as written and in reality.
    pub(crate) fn write(&self, target: &Path, last: Last) -> Result<Located, Refused> {
        let loc = self.find(target, last)?;
        if !self.holds(target, &loc) {
            return Err(Refused::outside(target));
        }
        // Git runs programs named in its own files (hooks, core.fsmonitor),
        // so writing them is running commands.
        if self.policy.shell == Shell::Deny && self.in_git_dir(&loc.real) {
            return Err(Refused(format!(
                "denied by local policy: {} is in a git directory and the shell is switched off",
                target.display()
            )));
        }
        Ok(loc)
    }

    fn in_git_dir(&self, real: &Path) -> bool {
        real.iter()
            .any(|c| same_or_below(Path::new(".git"), Path::new(c)))
    }

    /// Whether `target` is the workspace itself or an added directory.
    pub(crate) fn is_base(&self, target: &Path) -> bool {
        self.writable().iter().any(|d| d == target)
    }

    /// A path below the workspace whose real place is also below it: what
    /// may be sent to the server unasked. `None` if it is not, or is denied.
    pub(crate) fn project(
        &self,
        denied: &Denied,
        rel: &str,
        last: Last,
    ) -> Option<(PathBuf, Located)> {
        let path = self.root.join(rel);
        let loc = locate(&path, last).ok()?;
        let root = locate(&self.root, Last::Follow).ok()?.id()?;
        (loc.is_within(&root) && !denied.has(&path, &loc)).then_some((path, loc))
    }

    pub(crate) fn authorize_shell(&self, tool: &str) -> Result<(), Refused> {
        match self.policy.shell {
            Shell::Allow => Ok(()),
            Shell::Deny => Err(Refused(format!(
                "denied by local policy: {tool} is switched off ([policy] shell = \"deny\")"
            ))),
        }
    }
}
