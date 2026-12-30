//! Conservative screening for common credentials in free-form input.
//! A heuristic cannot identify every private value. Handoffs are always
//! reviewed by the user, even when this finds nothing.

pub fn likely_secret(text: &str) -> bool {
    let lower = text.to_ascii_lowercase();
    const MARKERS: &[&str] = &[
        "authorization",
        "bearer ",
        "password",
        "passwd",
        "passphrase",
        "jwt ",
        "private key",
        "private_key",
        "api key",
        "apikey",
        "api_key",
        "api-key",
        "access key",
        "access_key",
        "secret",
        "token",
        "cookie",
        "credential",
        "密码",
        "密钥",
        "令牌",
    ];
    if MARKERS.iter().any(|word| lower.contains(word)) {
        return true;
    }
    // URL userinfo such as protocol://user:password@host.
    if lower.split("://").skip(1).any(|rest| {
        rest.split(['/', '?', '#', ' ', '\n'])
            .next()
            .is_some_and(|host| host.contains('@'))
    }) {
        return true;
    }
    // Match prefixes at word boundaries, so "task-123" stays available.
    const PREFIXES: &[&str] = &[
        "sub_k_",
        "sublogin_",
        "sk-",
        "ghp_",
        "github_pat_",
        "glpat-",
        "akia",
        "xoxb-",
        "eyj",
    ];
    lower
        .split(|ch: char| !ch.is_ascii_alphanumeric() && !"-_".contains(ch))
        .any(|part| PREFIXES.iter().any(|prefix| part.starts_with(prefix)))
}
