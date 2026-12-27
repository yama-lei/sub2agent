//! `sub update`: npm replaces what npm installed. Anything else came from a
//! server's portal, a release or a build; we name the command and do not
//! run a program that a server hands out.

use std::path::Path;
use std::process::Command;

use crate::cloud::prog;

const NPM: [&str; 3] = ["install", "-g", "sub2agent@latest"];

/// Whether this is npm's global copy: `<prefix>/node_modules/@sub2agent/..`
/// or nested below `sub2agent`. pnpm, bun and others keep their own layout,
/// which npm must not write over.
fn from_npm(exe: &Path) -> bool {
    let parts: Vec<_> = exe
        .components()
        .map(|part| part.as_os_str().to_string_lossy())
        .collect();
    let ours = parts
        .windows(2)
        .any(|pair| pair[0] == "node_modules" && pair[1] == "@sub2agent");
    let other = |part: &str| matches!(part, ".pnpm" | "pnpm" | ".bun" | "_npx" | ".yarn");
    ours && !parts.iter().any(|part| other(part))
}

/// Returns the exit code.
pub fn run() -> anyhow::Result<i32> {
    let exe = std::env::current_exe()?;
    let exe = exe.canonicalize().unwrap_or(exe);
    println!("{} {} at {}", prog(), sub_host::VERSION, exe.display());
    let npm = format!("npm {}", NPM.join(" "));
    if !from_npm(&exe) {
        println!(
            "This copy was not installed by npm. Update it the way you installed it:\n  \
             team portal   Get started has the install command\n  \
             release file  https://github.com/yama-lei/sub2agent/releases\n  \
             npm           {npm}"
        );
        return Ok(1);
    }
    // Windows cannot replace a program that runs.
    if cfg!(windows) {
        println!("Run: {npm}");
        return Ok(1);
    }
    println!("Running: {npm}");
    let status = match Command::new("npm").args(NPM).status() {
        Ok(status) => status,
        Err(error) => anyhow::bail!("cannot run npm ({error}). Update with: {npm}"),
    };
    if !status.success() {
        return Ok(status.code().unwrap_or(1));
    }
    println!(
        "A Local Host of the old version may still run. Check with: {} doctor",
        prog()
    );
    Ok(0)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_npms_own_copy_is_updated_with_npm() {
        for path in [
            "/usr/lib/node_modules/@sub2agent/linux-x64/bin/sub2agent",
            "/usr/lib/node_modules/sub2agent/node_modules/@sub2agent/linux-x64/bin/sub2agent",
        ] {
            assert!(from_npm(Path::new(path)), "{path}");
        }
        for path in [
            "/home/u/.local/bin/sub2agent",
            "/home/u/.local/share/pnpm/global/5/.pnpm/x/node_modules/@sub2agent/linux-x64/bin/sub2agent",
            "/home/u/.npm/_npx/1/node_modules/@sub2agent/linux-x64/bin/sub2agent",
        ] {
            assert!(!from_npm(Path::new(path)), "{path}");
        }
    }
}
