/// Why a session could not be opened.
#[derive(Debug, thiserror::Error)]
pub enum Error {
    /// A setting is missing or wrong; nothing was sent.
    #[error("{0}")]
    Setup(String),
    /// No WebSocket came about. The message says what to do about it.
    #[error("{message}")]
    Dial {
        /// The HTTP status, when the server answered with one.
        status: Option<u16>,
        message: String,
        /// Nothing answers there now; the same attempt may work later.
        down: bool,
    },
    /// The server answered the hello with an error.
    #[error("server rejected session ({code}): {message}")]
    Rejected { code: String, message: String },
    /// The connection broke, or the server broke the protocol, before the
    /// session was open.
    #[error("{0}")]
    Broken(String),
}

/// Text from the server that will be shown: without control characters, so
/// it cannot drive the terminal, and not endless.
pub(crate) fn plain(text: &str) -> String {
    text.chars()
        .filter(|c| !c.is_control() || *c == '\n')
        .take(2000)
        .collect()
}
