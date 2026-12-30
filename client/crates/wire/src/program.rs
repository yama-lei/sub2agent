//! The path of the program that runs, for starting it once more.

use std::io;
use std::path::{Path, PathBuf};
use std::sync::OnceLock;

/// This program's file, as it was when first asked: `main` asks at once. npm
/// moves the old version aside before it deletes it, and the system then names
/// that other place. See [`current`] for what to start.
pub fn own() -> io::Result<PathBuf> {
    static OWN: OnceLock<PathBuf> = OnceLock::new();
    if let Some(own) = OWN.get() {
        return Ok(own.clone());
    }
    let exe = std::env::current_exe()?;
    Ok(OWN.get_or_init(|| exe).clone())
}

/// What to start for `program`. For this very program that is the version
/// that runs, also after an update replaced or removed its file: on Linux
/// the kernel keeps it. Any other program is returned as it is.
pub fn current(program: &Path) -> PathBuf {
    #[cfg(target_os = "linux")]
    {
        use std::os::unix::fs::MetadataExt;
        const RUNNING: &str = "/proc/self/exe";
        let id = |path: &Path| std::fs::metadata(path).ok().map(|m| (m.dev(), m.ino()));
        if own().is_ok_and(|own| own == program)
            && let Some(running) = id(Path::new(RUNNING))
            && id(program) != Some(running)
        {
            return RUNNING.into();
        }
    }
    program.into()
}
