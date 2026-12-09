package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// MaxCredentialBytes caps one credential file read back from a session.
const MaxCredentialBytes = 1 << 20

// Credential files, relative to the account HOME.
const (
	ClaudeCredentialsFile = ".claude/.credentials.json"
	// ClaudeAccountFile is not Claude Code's: it carries the account's
	// oauthAccount profile from its sign-in into the seeded .claude.json.
	ClaudeAccountFile = ".claude/oauth-account.json"
	CodexAuthFile     = ".codex/auth.json"
	PiAuthFile        = ".pi/agent/auth.json"
	// AgyTokenFile is where agy keeps its login when it has no keyring to
	// use (no D-Bus session), as in the sandbox.
	AgyTokenFile = ".gemini/antigravity-cli/antigravity-oauth-token"
)

// CredentialFiles lists, relative to the account HOME, the files an agent
// CLI rewrites when it refreshes its login.
func CredentialFiles(agent string) []string {
	switch agent {
	case "claude":
		return []string{ClaudeCredentialsFile}
	case "codex":
		return []string{CodexAuthFile}
	case "pi":
		return []string{PiAuthFile}
	case "agy":
		return []string{AgyTokenFile}
	}
	return nil
}

// CredentialWatch notices credential files a session's CLI rewrote, so a
// refreshed (and possibly rotated) token can be stored for the next session.
type CredentialWatch struct {
	home string
	mu   sync.Mutex
	last map[string][]byte // rel -> content last seeded or stored; nil = absent
}

// WatchCredentials snapshots the account's credential files right after
// SeedAccountHome: the injected ones plus the agent's well-known files.
func WatchCredentials(home, agent string, injected map[string][]byte) *CredentialWatch {
	w := &CredentialWatch{home: home, last: map[string][]byte{}}
	for rel := range injected {
		w.last[rel] = nil
	}
	for _, rel := range CredentialFiles(agent) {
		w.last[rel] = nil
	}
	for rel := range w.last {
		if b, err := ReadCredential(home, rel); err == nil {
			w.last[rel] = b
		}
	}
	return w
}

// Changes returns the credential files whose content differs from the last
// snapshot. Files that are not plain regular files reached without
// symlinks, are oversized, or (for JSON) do not parse are left out: the CLI
// controls its HOME, and a half-written or planted file must never replace
// a working credential.
func (w *CredentialWatch) Changes() map[string][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string][]byte{}
	for rel, old := range w.last {
		b, err := ReadCredential(w.home, rel)
		if err != nil || len(b) == 0 || bytes.Equal(b, old) {
			continue
		}
		if (strings.HasSuffix(rel, ".json") || json.Valid(old)) && !json.Valid(b) {
			continue
		}
		out[rel] = b
	}
	return out
}

// Commit records stored changes as the new baseline.
func (w *CredentialWatch) Commit(stored map[string][]byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for rel, b := range stored {
		w.last[rel] = b
	}
}

// Files lists the watched paths, sorted.
func (w *CredentialWatch) Files() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.last))
	for rel := range w.last {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}

// ReadCredential reads home/rel without following a symlink at any step
// (each component is opened with O_NOFOLLOW relative to the previous one,
// so a swap between check and open cannot redirect it) and only if the
// result is a regular, singly linked file of at most MaxCredentialBytes.
func ReadCredential(home, rel string) ([]byte, error) {
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return nil, fmt.Errorf("credential path %q is not a clean relative path", rel)
		}
	}
	dfd, err := unix.Open(home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for i, p := range parts {
		flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		fd, err := unix.Openat(dfd, p, flags, 0)
		unix.Close(dfd)
		if err != nil {
			return nil, err
		}
		dfd = fd
	}
	f := os.NewFile(uintptr(dfd), rel)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("credential is not a regular file")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return nil, errors.New("credential has extra hard links")
	}
	if fi.Size() > MaxCredentialBytes {
		return nil, errors.New("credential too large")
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxCredentialBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxCredentialBytes {
		return nil, errors.New("credential too large")
	}
	return b, nil
}
