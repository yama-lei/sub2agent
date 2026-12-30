//! Updates. npm replaces what npm installed: by itself, once a day in the
//! background, or with `sub update`. Any other copy came from a server's
//! portal, a release or a build; we name the command and do not run a program
//! that a server hands out.
//!
//! Replacing the files is safe while conversations are open: those go on
//! with the version they started with (`sub_wire::program`), and versions
//! share a Local Host (`sub_host::ipc::connect`).

use std::fs::File;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};
use std::time::{Duration, SystemTime};

use anyhow::Context as _;
use serde::{Deserialize, Serialize};
use sub_host::{VERSION, release};
use sub_wire::config;

use crate::cloud::prog;

const LATEST: &str = "sub2agent@latest";
const EVERY: Duration = Duration::from_secs(24 * 60 * 60);

/// npm's global copy, `<prefix>/lib/node_modules/sub2agent`.
struct Npm {
    prefix: PathBuf,
    modules: PathBuf,
}

impl Npm {
    /// The copy `exe` belongs to: `<modules>/@sub2agent/..` or nested below
    /// `sub2agent`. pnpm, bun and others keep their own layout, which npm
    /// must not write over, and a project's own copy is the project's.
    fn of(exe: &Path) -> Option<Self> {
        let parts: Vec<_> = exe
            .components()
            .map(|part| part.as_os_str().to_string_lossy())
            .collect();
        let foreign = |part: &str| {
            matches!(
                part,
                ".pnpm" | "pnpm" | ".bun" | "_npx" | ".yarn" | ".volta"
            ) || part.starts_with("npm-sub2agent") // mise
        };
        if parts.iter().any(|part| foreign(part)) {
            return None;
        }
        let first = parts.iter().position(|part| part == "node_modules")?;
        let below: Vec<_> = parts[first + 1..].iter().map(AsRef::as_ref).collect();
        if !matches!(
            below[..],
            ["@sub2agent", ..] | ["sub2agent", "node_modules", "@sub2agent", ..]
        ) {
            return None;
        }
        let modules: PathBuf = exe.components().take(first + 1).collect();
        let above = modules.parent()?;
        let prefix = if cfg!(windows) {
            above
        } else {
            above.file_name().filter(|name| *name == "lib")?;
            above.parent()?
        };
        Some(Self {
            prefix: prefix.into(),
            modules,
        })
    }

    fn own() -> Option<Self> {
        let exe = sub_wire::program::own().ok()?;
        Self::of(&exe.canonicalize().unwrap_or(exe))
    }

    /// The version that the next start runs. None for a linked checkout.
    fn installed(&self) -> Option<String> {
        #[derive(Deserialize)]
        struct Manifest {
            version: String,
        }
        let package = self.modules.join("sub2agent");
        if std::fs::symlink_metadata(&package).ok()?.is_symlink() {
            return None;
        }
        let text = std::fs::read(package.join("package.json")).ok()?;
        let manifest: Manifest = serde_json::from_slice(&text).ok()?;
        release(&manifest.version).map(|_| manifest.version)
    }

    fn install(&self, package: &str) -> Vec<String> {
        [
            "install",
            "-g",
            "--prefix",
            &self.prefix.to_string_lossy(),
            package,
        ]
        .map(String::from)
        .to_vec()
    }

    #[cfg(unix)]
    fn writable(&self) -> bool {
        let access = rustix::fs::Access::WRITE_OK;
        [&self.modules, &self.prefix.join("bin")]
            .iter()
            .all(|dir| rustix::fs::access(*dir, access).is_ok())
    }

    /// Windows cannot replace a program that runs.
    #[cfg(not(unix))]
    fn writable(&self) -> bool {
        false
    }

    /// npm away from the user's project, whose `.npmrc` could name another
    /// registry, and without our key.
    fn command(&self, npm: &Path, args: &[String]) -> Command {
        let mut command = Command::new(npm);
        command
            .args(args)
            .current_dir(&self.prefix)
            .env_remove("SUB2AGENT_TOKEN");
        command
    }
}

fn find_npm() -> anyhow::Result<PathBuf> {
    sub_host::look::look_path("npm").context("npm is not on PATH")
}

/// `sub update`. Returns the exit code.
pub fn run() -> anyhow::Result<i32> {
    let exe = sub_wire::program::own()?;
    println!("{} {VERSION} at {}", prog(), exe.display());
    let Some(npm) = Npm::own() else {
        println!(
            "This copy was not installed by npm. Update it the way you installed it:\n  \
             team portal   Get started has the install command\n  \
             release file  https://github.com/yama-lei/sub2agent/releases\n  \
             npm           npm install -g {LATEST}"
        );
        return Ok(1);
    };
    let args = npm.install(LATEST);
    let words: Vec<_> = args.iter().map(|word| crate::quoted(word)).collect();
    let line = format!("npm {}", words.join(" "));
    if cfg!(windows) {
        println!("Run: {line}");
        return Ok(1);
    }
    println!("Running: {line}");
    let status = find_npm()
        .and_then(|program| Ok(npm.command(&program, &args).status()?))
        .map_err(|error| anyhow::anyhow!("cannot run npm ({error}). Update with: {line}"))?;
    if !status.success() {
        return Ok(status.code().unwrap_or(1));
    }
    if let Some(version) = npm.installed() {
        println!("{version} is installed. Open conversations keep the old version until they end.");
    }
    Ok(0)
}

/// What the last check found, in `<state>/update/state.json`.
#[derive(Default, Serialize, Deserialize)]
struct State {
    /// Unix time, whether or not the check worked.
    checked: u64,
    #[serde(default)]
    latest: String,
}

impl State {
    fn read(dir: &Path) -> Self {
        std::fs::read(dir.join("state.json"))
            .ok()
            .and_then(|text| serde_json::from_slice(&text).ok())
            .unwrap_or_default()
    }

    /// Before the epoch or in the future: the clock was wrong, check again.
    fn due(&self, now: u64) -> bool {
        now.checked_sub(self.checked)
            .is_none_or(|age| age >= EVERY.as_secs())
    }

    fn write(&self, dir: &Path) -> std::io::Result<()> {
        let new = dir.join("state.json.new");
        std::fs::write(&new, serde_json::to_vec(self)?)?;
        std::fs::rename(new, dir.join("state.json"))
    }
}

fn now() -> u64 {
    SystemTime::now()
        .duration_since(SystemTime::UNIX_EPOCH)
        .map_or(0, |since| since.as_secs())
}

fn dir() -> anyhow::Result<PathBuf> {
    let config = config::default_client_path()?;
    Ok(config::client_state_dir(&config)?.join("update"))
}

fn wanted() -> bool {
    config::default_client_path()
        .and_then(|path| config::load_client(&path))
        .is_ok_and(|cfg| cfg.tui.auto_update != Some(false))
}

/// Starts the day's check, which goes on after this process ends. The
/// interface never waits for it nor shows its failure.
pub fn start() {
    if release(VERSION).is_none() || Npm::own().is_none() || !wanted() {
        return;
    }
    let _ = (|| -> anyhow::Result<()> {
        let dir = dir()?;
        if !State::read(&dir).due(now()) {
            return Ok(());
        }
        sub_host::private::create_dir(&dir)?;
        // Only the last run is of interest.
        let _ = std::fs::remove_file(dir.join("log"));
        let log = sub_host::private::append(&dir.join("log"))?;
        let exe = sub_wire::program::own()?;
        sub_host::ipc::spawn_detached(&exe, &["update", "--background"], log)?;
        Ok(())
    })();
}

/// `sub update --background`; what it prints goes to the log.
pub fn background() -> anyhow::Result<()> {
    sub_host::ipc::detach_self();
    if release(VERSION).is_none() || !wanted() {
        return Ok(());
    }
    let npm = Npm::own().context("npm did not install this copy")?;
    check(&npm, &find_npm()?, &dir()?)
}

/// Looks for a newer version and installs it, unless another process does or
/// the last check is recent.
fn check(npm: &Npm, program: &Path, dir: &Path) -> anyhow::Result<()> {
    sub_host::private::create_dir(dir)?;
    let lock = File::create(dir.join("lock"))?;
    if lock.try_lock().is_err() {
        return Ok(());
    }
    let mut state = State::read(dir);
    if !state.due(now()) {
        return Ok(());
    }
    // First, so that a failure is not repeated at every start.
    state.checked = now();
    state.write(dir)?;

    let installed = npm
        .installed()
        .context("no released version is installed")?;
    let output = |args: &[&str]| -> anyhow::Result<Output> {
        let args: Vec<_> = args.iter().map(|arg| (*arg).to_string()).collect();
        let output = npm.command(program, &args).output()?;
        anyhow::ensure!(
            output.status.success(),
            "npm {}: {}",
            args.join(" "),
            String::from_utf8_lossy(&output.stderr)
        );
        Ok(output)
    };
    let answer = output(&["view", LATEST, "version"])?;
    let latest = String::from_utf8_lossy(&answer.stdout).trim().to_string();
    // It becomes an argument and a message: digits and dots only.
    anyhow::ensure!(release(&latest).is_some(), "npm named no version");
    state.latest.clone_from(&latest);
    state.write(dir)?;
    if release(&latest) <= release(&installed) || !npm.writable() {
        return Ok(());
    }
    let package = format!("sub2agent@{latest}");
    // Downloads first: while npm swaps the files, `sub` cannot start.
    if let Some(platform) = platform() {
        let _ = output(&[
            "cache",
            "add",
            &package,
            &format!("@sub2agent/{platform}@{latest}"),
        ]);
    }
    let args = npm.install(&package);
    let mut args: Vec<_> = args.iter().map(String::as_str).collect();
    args.extend(["--ignore-scripts", "--no-audit", "--no-fund"]);
    output(&args)?;
    println!("{installed} -> {latest}");
    Ok(())
}

/// The name of this machine's package.
fn platform() -> Option<String> {
    let os = match std::env::consts::OS {
        "macos" => "darwin",
        "windows" => "win32",
        "linux" => "linux",
        _ => return None,
    };
    let arch = match std::env::consts::ARCH {
        "x86_64" => "x64",
        "aarch64" => "arm64",
        _ => return None,
    };
    Some(format!("{os}-{arch}"))
}

/// What to say of a version later than this one: it is installed, or there
/// is one.
pub fn news() -> Option<String> {
    release(VERSION)?;
    let state = State::read(&dir().ok()?);
    message(VERSION, Npm::own()?.installed().as_deref(), &state.latest)
}

fn message(mine: &str, installed: Option<&str>, latest: &str) -> Option<String> {
    let prog = crate::quoted(&prog());
    let mine = release(mine)?;
    if let Some(version) = installed.filter(|v| release(v) > Some(mine)) {
        return Some(format!(
            "{prog} {version} is installed: it runs from the next start on."
        ));
    }
    (release(latest)? > mine)
        .then(|| format!("{prog} {latest} is available. Install it with: {prog} update"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    #[cfg(unix)]
    fn only_npms_own_copy_is_updated_with_npm() {
        for path in [
            "/n/lib/node_modules/@sub2agent/linux-x64/bin/sub2agent",
            "/n/lib/node_modules/sub2agent/node_modules/@sub2agent/linux-x64/bin/sub2agent",
        ] {
            let npm = Npm::of(Path::new(path)).expect(path);
            assert_eq!(npm.prefix, Path::new("/n"));
            assert_eq!(npm.modules, Path::new("/n/lib/node_modules"));
        }
        for path in [
            "/home/u/.local/bin/sub2agent",
            "/home/u/project/node_modules/@sub2agent/linux-x64/bin/sub2agent",
            "/home/u/.local/share/pnpm/global/5/.pnpm/x/node_modules/@sub2agent/linux-x64/bin/sub2agent",
            "/home/u/.npm/_npx/1/node_modules/@sub2agent/linux-x64/bin/sub2agent",
            "/home/u/.volta/tools/image/packages/sub2agent/lib/node_modules/sub2agent/node_modules/@sub2agent/linux-x64/bin/sub2agent",
            "/home/u/mise/installs/npm-sub2agent/0.2.2/lib/node_modules/sub2agent/node_modules/@sub2agent/linux-x64/bin/sub2agent",
        ] {
            assert!(Npm::of(Path::new(path)).is_none(), "{path}");
        }
    }

    #[test]
    fn says_what_is_newer_than_this_process() {
        let say = |installed, latest| message("0.2.2", installed, latest).unwrap_or_default();
        assert!(say(Some("0.2.3"), "0.2.3").contains("0.2.3 is installed"));
        assert!(say(Some("0.2.2"), "0.2.3").contains("update"));
        assert_eq!(say(Some("0.2.2"), "0.2.2"), "");
        // Went back on purpose, or never checked.
        assert_eq!(say(Some("0.2.1"), ""), "");
        assert_eq!(say(None, "0.2.3; rm -rf ~"), "");
    }

    #[test]
    fn checks_once_a_day() {
        let day = EVERY.as_secs();
        let state = State {
            checked: 5 * day,
            latest: String::new(),
        };
        assert!(!state.due(5 * day) && !state.due(6 * day - 1));
        assert!(state.due(6 * day) && state.due(4 * day));
        assert!(State::default().due(now()));
    }

    /// Runs `check` with a program that stands in for npm: it records its
    /// arguments and folder, names `latest`, and installs like npm.
    #[cfg(unix)]
    struct Rig {
        dir: tempfile::TempDir,
        npm: Npm,
    }

    #[cfg(unix)]
    impl Rig {
        fn new(installed: &str, latest: &str) -> Self {
            use std::os::unix::fs::PermissionsExt;
            let dir = tempfile::tempdir().unwrap();
            let prefix = dir.path().join("prefix");
            let modules = prefix.join("lib/node_modules");
            std::fs::create_dir_all(modules.join("sub2agent")).unwrap();
            std::fs::create_dir_all(prefix.join("bin")).unwrap();
            let manifest = modules.join("sub2agent/package.json");
            std::fs::write(&manifest, format!("{{\"version\":\"{installed}\"}}")).unwrap();
            let script = format!(
                "#!/bin/sh\necho \"$PWD: $*\" >> '{calls}'\ncase $1 in\n\
                 view) echo '{latest}';;\n\
                 install) echo '{{\"version\":\"{latest}\"}}' > '{manifest}';;\nesac\n",
                calls = dir.path().join("calls").display(),
                manifest = manifest.display(),
            );
            let program = dir.path().join("npm");
            std::fs::write(&program, script).unwrap();
            std::fs::set_permissions(&program, PermissionsExt::from_mode(0o755)).unwrap();
            Self {
                dir,
                npm: Npm { prefix, modules },
            }
        }

        fn check(&self) -> anyhow::Result<()> {
            let dir = self.dir.path();
            check(&self.npm, &dir.join("npm"), &dir.join("update"))
        }

        fn calls(&self) -> Vec<String> {
            std::fs::read_to_string(self.dir.path().join("calls"))
                .unwrap_or_default()
                .lines()
                .map(String::from)
                .collect()
        }
    }

    #[test]
    #[cfg(unix)]
    fn a_new_version_is_installed_where_this_one_is() {
        let rig = Rig::new("0.2.2", "0.2.3");
        rig.check().unwrap();
        assert_eq!(rig.npm.installed().as_deref(), Some("0.2.3"));
        let prefix = rig.npm.prefix.display();
        let calls = rig.calls();
        assert!(
            calls
                .iter()
                .all(|call| call.starts_with(&format!("{prefix}: "))),
            "{calls:?}"
        );
        let install = calls.last().unwrap();
        assert!(install.contains(&format!(" --prefix {prefix} sub2agent@0.2.3 ")));
        assert!(install.contains("--ignore-scripts"));
        // Once a day.
        rig.check().unwrap();
        assert_eq!(rig.calls().len(), calls.len());
    }

    #[test]
    #[cfg(unix)]
    fn nothing_is_installed_without_a_later_release() {
        for (installed, latest) in [
            ("0.2.3", "0.2.3"),
            ("0.10.0", "0.9.9"),
            ("0.2.3", "0.3.0-rc.1"),
            ("0.2.3", "--registry=http://x"),
            ("0.0.0-dev.g1", "0.2.3"),
        ] {
            let rig = Rig::new(installed, latest);
            let _ = rig.check();
            let calls = rig.calls();
            assert!(
                calls.iter().all(|call| call.contains(": view ")),
                "{installed} {latest}: {calls:?}"
            );
        }
    }

    #[test]
    #[cfg(unix)]
    fn two_checks_do_not_install_at_once() {
        let rig = Rig::new("0.2.2", "0.2.3");
        let dir = rig.dir.path().join("update");
        sub_host::private::create_dir(&dir).unwrap();
        let other = File::create(dir.join("lock")).unwrap();
        other.lock().unwrap();
        rig.check().unwrap();
        assert!(rig.calls().is_empty());
    }
}
