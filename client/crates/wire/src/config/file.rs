use std::ffi::OsString;
use std::fs;
use std::io::{self, Write as _};
use std::path::{Path, PathBuf};

use sha2::{Digest, Sha256};

use super::{ClientConfig, ConfigError, read, write};
use crate::secret::Secret;

/// All sibling profile state goes under one root the tool gate can protect.
pub const CUSTOM_STATE_DIR: &str = ".sub2agent-state";

/// Beside the other state: what `sub mcp serve` calls this computer.
pub const MACHINE_ID_FILE: &str = "machine-id";

/// The Host and TUI use the same state root for a config. Keep the
/// standard name's historical paths. No old record identifies which
/// custom profile created it, so never import the shared files implicitly.
pub fn client_state_dir(config: &Path) -> io::Result<PathBuf> {
    let abs = std::path::absolute(config)?;
    let name = abs
        .file_name()
        .and_then(|name| name.to_str())
        .ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::InvalidInput,
                "expected a UTF-8 config filename",
            )
        })?;
    if name == "config.toml" {
        return Ok(abs.with_file_name(""));
    }
    let digest = Sha256::digest(name.as_bytes());
    let scope: String = digest[..8].iter().map(|b| format!("{b:02x}")).collect();
    Ok(abs.with_file_name(CUSTOM_STATE_DIR).join(scope))
}

/// `SUB2AGENT_CONFIG`, or `sub2agent/config.toml` in `XDG_CONFIG_HOME` or
/// `~/.config`, on every platform. Without a home directory this is an error,
/// since a path below the current directory is one a repository
/// could supply.
pub fn default_client_path() -> Result<PathBuf, ConfigError> {
    client_path(|name| std::env::var_os(name), std::env::home_dir())
}

fn client_path(
    env: impl Fn(&str) -> Option<OsString>,
    home: Option<PathBuf>,
) -> Result<PathBuf, ConfigError> {
    let env = |name| env(name).filter(|v| !v.is_empty());
    if let Some(path) = env("SUB2AGENT_CONFIG") {
        return Ok(path.into());
    }
    let dir = match env("XDG_CONFIG_HOME") {
        Some(dir) => dir.into(),
        None => home
            .filter(|h| h.is_absolute())
            .ok_or(ConfigError::NoHome)?
            .join(".config"),
    };
    Ok(dir.join("sub2agent").join("config.toml"))
}

/// Reads the configuration at `path` over the defaults; no file there means
/// the defaults. `SUB2AGENT_SERVER` and `SUB2AGENT_TOKEN` override it.
pub fn load_client(path: &Path) -> Result<ClientConfig, ConfigError> {
    load_client_with(path, |name| std::env::var_os(name))
}

/// [`load_client`] with another source of environment variables.
pub fn load_client_with(
    path: &Path,
    env: impl Fn(&str) -> Option<OsString>,
) -> Result<ClientConfig, ConfigError> {
    let env = |name| match env(name).map(OsString::into_string) {
        None => Ok(None),
        Some(Ok(value)) => Ok(Some(value).filter(|v| !v.is_empty())),
        Some(Err(_)) => Err(ConfigError::NotUnicode(name)),
    };
    let mut config = read_client_file(path)?;
    config.override_identity(env("SUB2AGENT_SERVER")?, env("SUB2AGENT_TOKEN")?);
    Ok(config)
}

impl ClientConfig {
    /// A server or API key override starts a different sign-in. Never send
    /// credentials from a previous identity to the new endpoint.
    pub fn override_identity(&mut self, server: Option<String>, token: Option<String>) {
        if let Some(server) = server.filter(|s| *s != self.server) {
            self.server = server;
            self.token = Secret::default();
            self.transcript.key = Secret::default();
        }
        if let Some(token) = token.filter(|v| v != self.token.expose()) {
            self.token = Secret::new(token);
            self.transcript.key = Secret::default();
        }
    }
}

/// Reads what the file at `path` holds, over the defaults and without the
/// environment.
pub fn read_client_file(path: &Path) -> Result<ClientConfig, ConfigError> {
    let text = match fs::read_to_string(path) {
        Ok(text) => text,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(ClientConfig::default()),
        Err(e) => return Err(io_error(path, e)),
    };
    read::client(&text).map_err(|e| in_file(path, e))
}

/// Changes the configuration at `path`, keeping every setting `change` leaves
/// alone. A change that would not load again is refused and the file kept.
pub fn update_client(
    path: &Path,
    change: impl FnOnce(&mut ClientConfig),
) -> Result<(), ConfigError> {
    let mut config = read_client_file(path)?;
    change(&mut config);
    write_client(path, &config)
}

/// Writes a configuration, replacing the file in one step (mode 0600, new
/// directories 0700). Refuses one that would not load.
pub fn write_client(path: &Path, config: &ClientConfig) -> Result<(), ConfigError> {
    config.validate().map_err(|e| in_file(path, e))?;
    let dir = match path.parent() {
        Some(dir) if !dir.as_os_str().is_empty() => dir,
        _ => Path::new("."),
    };
    let mut builder = fs::DirBuilder::new();
    builder.recursive(true);
    #[cfg(unix)]
    std::os::unix::fs::DirBuilderExt::mode(&mut builder, 0o700);
    builder.create(dir).map_err(|e| io_error(dir, e))?;
    // The library creates its files 0600.
    let mut file = tempfile::Builder::new()
        .prefix(".config-")
        .suffix(".toml")
        .tempfile_in(dir)
        .map_err(|e| io_error(dir, e))?;
    file.write_all(write::client(config).as_bytes())
        .and_then(|()| file.as_file().sync_all())
        .map_err(|e| io_error(path, e))?;
    file.persist(path).map_err(|e| io_error(path, e.error))?;
    Ok(())
}

/// This computer's random id for `sub mcp serve`, made on first use. It says
/// nothing about the computer.
pub fn machine_id(config: &Path) -> io::Result<String> {
    let dir = client_state_dir(config)?;
    let path = dir.join(MACHINE_ID_FILE);
    if let Err(e) = fs::symlink_metadata(&path) {
        if e.kind() != io::ErrorKind::NotFound {
            return Err(e);
        }
        let mut builder = fs::DirBuilder::new();
        builder.recursive(true);
        #[cfg(unix)]
        std::os::unix::fs::DirBuilderExt::mode(&mut builder, 0o700);
        builder.create(&dir)?;
        let id = crate::crypto::random_hex::<16>().map_err(io::Error::other)?;
        let mut file = tempfile::Builder::new()
            .prefix(".machine-")
            .tempfile_in(&dir)?;
        file.write_all(id.as_bytes())?;
        // Another client may be first; its id counts then.
        if let Err(e) = file.persist_noclobber(&path)
            && e.error.kind() != io::ErrorKind::AlreadyExists
        {
            return Err(e.error);
        }
    }
    let id = fs::read_to_string(&path)?.trim().to_string();
    if id.len() != 32 || !id.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f')) {
        return Err(io::Error::other(format!(
            "{} is damaged; delete it to get a new one, and allow this machine again",
            path.display()
        )));
    }
    Ok(id)
}

fn io_error(path: &Path, source: io::Error) -> ConfigError {
    ConfigError::Io {
        path: path.into(),
        source,
    }
}

fn in_file(path: &Path, source: ConfigError) -> ConfigError {
    ConfigError::File {
        path: path.into(),
        source: Box::new(source),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn missing_home_is_an_error_not_a_path_in_the_current_directory() {
        let none = |_: &str| None;
        for home in [None, Some(PathBuf::new()), Some(PathBuf::from("rel"))] {
            assert!(matches!(client_path(none, home), Err(ConfigError::NoHome)));
        }
        let home = std::env::temp_dir();
        assert_eq!(
            client_path(none, Some(home.clone())).unwrap(),
            home.join(".config/sub2agent/config.toml")
        );
        let xdg = |name: &str| (name == "XDG_CONFIG_HOME").then(|| "/x".into());
        assert_eq!(
            client_path(xdg, None).unwrap(),
            Path::new("/x/sub2agent/config.toml")
        );
        let direct = |name: &str| (name == "SUB2AGENT_CONFIG").then(|| "/a.toml".into());
        assert_eq!(client_path(direct, None).unwrap(), Path::new("/a.toml"));
    }
}
