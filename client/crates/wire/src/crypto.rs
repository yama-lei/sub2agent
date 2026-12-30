//! Transcript encryption, the format of Go's `internal/crypto` box:
//! AES-256-GCM, a random 12-byte nonce before ciphertext and tag.
//!
//! The server's own uses of that package (API keys, the master key file,
//! password hashes) stay in Go.

use std::fmt;

use aes_gcm::aead::{Aead, Payload};
use aes_gcm::{Aes256Gcm, Key, KeyInit, Nonce};

pub const KEY_SIZE: usize = 32;
const NONCE_SIZE: usize = 12;
const TAG_SIZE: usize = 16;

/// Why a key or a sealed value was refused; never says more, so it can be
/// logged.
#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum CryptoError {
    #[error("the ciphertext is too short")]
    TooShort,
    #[error("wrong key, or the data was changed")]
    Open,
    #[error("encryption failed")]
    Seal,
    #[error("the system has no random numbers")]
    Random,
}

/// Encrypts and decrypts with one key.
pub struct KeyBox(Aes256Gcm);

impl fmt::Debug for KeyBox {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("KeyBox")
    }
}

impl KeyBox {
    pub fn new(key: &[u8; KEY_SIZE]) -> Self {
        Self(Aes256Gcm::new(&Key::<Aes256Gcm>::from(*key)))
    }

    /// Encrypts; empty stays empty.
    pub fn seal(&self, plain: &[u8]) -> Result<Vec<u8>, CryptoError> {
        if plain.is_empty() {
            return Ok(Vec::new());
        }
        self.seal_with(plain, b"")
    }

    /// Decrypts what [`KeyBox::seal`] made; empty stays empty.
    pub fn open(&self, sealed: &[u8]) -> Result<Vec<u8>, CryptoError> {
        if sealed.is_empty() {
            return Ok(Vec::new());
        }
        self.open_with(sealed, b"")
    }

    /// Encrypts bound to `aad`: only [`KeyBox::open_with`] with the same
    /// `aad` opens it.
    pub fn seal_with(&self, plain: &[u8], aad: &[u8]) -> Result<Vec<u8>, CryptoError> {
        let nonce = random::<NONCE_SIZE>()?;
        let mut out = nonce.to_vec();
        let sealed = self
            .0
            .encrypt(&Nonce::from(nonce), Payload { msg: plain, aad })
            .map_err(|_| CryptoError::Seal)?;
        out.extend(sealed);
        Ok(out)
    }

    pub fn open_with(&self, sealed: &[u8], aad: &[u8]) -> Result<Vec<u8>, CryptoError> {
        if sealed.len() < NONCE_SIZE + TAG_SIZE {
            return Err(CryptoError::TooShort);
        }
        let (nonce, msg) = sealed.split_at(NONCE_SIZE);
        let nonce: [u8; NONCE_SIZE] = nonce.try_into().map_err(|_| CryptoError::TooShort)?;
        self.0
            .decrypt(&Nonce::from(nonce), Payload { msg, aad })
            .map_err(|_| CryptoError::Open)
    }
}

/// `N` random bytes as lowercase hex.
pub fn random_hex<const N: usize>() -> Result<String, CryptoError> {
    Ok(random::<N>()?.iter().map(|b| format!("{b:02x}")).collect())
}

fn random<const N: usize>() -> Result<[u8; N], CryptoError> {
    let mut out = [0u8; N];
    getrandom::fill(&mut out).map_err(|_| CryptoError::Random)?;
    Ok(out)
}
