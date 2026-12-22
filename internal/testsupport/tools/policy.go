// Package tools implements the zero-trust local tool runtime and policy gate
// running on the user's machine (sub / sub2agent).
package tools

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// InsideDir reports whether target resolves inside root (preventing ../ escapes).
func InsideDir(root, target string) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absTarget := target
	if !filepath.IsAbs(absTarget) {
		absTarget = filepath.Join(absRoot, absTarget)
	}
	absTarget, err = filepath.Abs(absTarget)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// SensitivePath reports whether path touches well-known local credential stores
// that sub denies by default regardless of remote requests. Case is ignored:
// on macOS and Windows ~/.SSH is ~/.ssh.
func SensitivePath(homeDir, target string) bool {
	if homeDir == "" {
		return false
	}
	blocked := []string{
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(homeDir, ".aws"),
		filepath.Join(homeDir, ".gnupg"),
		filepath.Join(homeDir, ".config", "sub2agent"),
	}
	for _, dir := range blocked {
		if insideDirFold(dir, target) {
			return true
		}
	}
	return false
}

// insideDirFold is InsideDir without regard to case. It only ever denies.
func insideDirFold(root, target string) bool {
	return InsideDir(root, target) || InsideDir(strings.ToLower(root), strings.ToLower(target))
}

// homeDir finds the user's home directory, from the user database when the
// environment does not name one; "" when it is unknown.
func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil && filepath.IsAbs(h) {
		return h
	}
	if u, err := user.Current(); err == nil && filepath.IsAbs(u.HomeDir) {
		return u.HomeDir
	}
	return ""
}

// processFile reports whether a resolved path is a file of one process, such
// as /proc/<pid>/environ, which holds the secrets this client was started with.
func processFile(real string) bool {
	rest, ok := strings.CutPrefix(real, "/proc/")
	return ok && rest != "" && rest[0] >= '0' && rest[0] <= '9'
}

// gitFile reports whether p is a .git directory or file, or inside one.
func gitFile(p string) bool {
	for _, c := range strings.Split(filepath.ToSlash(p), "/") {
		if strings.EqualFold(c, ".git") {
			return true
		}
	}
	return false
}

// oddWindowsPath reports whether p is spelled so that Windows may open
// another path than the one the gate compares: network and device paths,
// drive-relative paths, and the names of oddWindowsName.
func oddWindowsPath(p string) bool {
	p = strings.ReplaceAll(p, "/", `\`)
	if len(p) < 3 || p[1] != ':' || p[2] != '\\' {
		return true
	}
	return oddWindowsName(p[3:])
}

// oddWindowsName reports whether a relative path has an alternate stream
// ("a:b"), or a trailing dot or space, which Windows drops.
func oddWindowsName(rel string) bool {
	if rel == "." {
		return false
	}
	for _, c := range strings.Split(strings.ReplaceAll(rel, "/", `\`), `\`) {
		if strings.Contains(c, ":") || strings.HasSuffix(c, ".") || strings.HasSuffix(c, " ") {
			return true
		}
	}
	return false
}

// RealPath resolves every symlink in p, including a dangling final link and
// links in a parent of a not-yet-existing file, so the gate judges where an
// operation actually lands. ok is false when the path cannot be resolved (a
// loop, more than 40 links, no permission, ".." behind a missing directory);
// callers must then deny.
func RealPath(p string) (string, bool) {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r, true
	}
	// Part of the path does not exist. Walk it as the kernel does: a link's
	// target counts from the directory the link really is in.
	sep := string(filepath.Separator)
	split := func(p string) (string, []string) {
		vol := filepath.VolumeName(p)
		return vol + sep, strings.Split(p[len(vol):], sep)
	}
	if !filepath.IsAbs(p) {
		return "", false
	}
	at, todo := split(p)
	links, missing := 0, false
	for len(todo) > 0 {
		c := todo[0]
		todo = todo[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if missing {
				return "", false
			}
			at = filepath.Dir(at)
			continue
		}
		next := filepath.Join(at, c)
		if missing {
			at = next
			continue
		}
		fi, err := os.Lstat(next)
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			if runtime.GOOS == "windows" {
				// EvalSymlinks expands 8.3 aliases in the existing root.
				// Normalize the existing prefix the same way for new files.
				parent, err := filepath.EvalSymlinks(at)
				if err != nil {
					return "", false
				}
				next = filepath.Join(parent, c)
			}
			at, missing = next, true
			continue
		}
		if err != nil {
			return "", false
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			at = next
			continue
		}
		if links++; links > 40 {
			return "", false
		}
		t, err := os.Readlink(next)
		if err != nil {
			return "", false
		}
		t = filepath.FromSlash(t)
		if filepath.IsAbs(t) {
			var rest []string
			at, rest = split(t)
			todo = append(rest, todo...)
		} else if strings.HasPrefix(t, sep) || filepath.VolumeName(t) != "" {
			return "", false // relative to a drive
		} else {
			todo = append(strings.Split(t, sep), todo...)
		}
	}
	return at, true
}
