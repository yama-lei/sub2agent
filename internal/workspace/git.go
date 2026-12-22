package workspace

// Git and files of a checkout. Git always runs inside the box: a tenant
// controls the repository's configuration, which can name programs to run.

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/yama-lei/sub2agent/internal/crypto"
)

const (
	cloneTimeout = 15 * time.Minute
	setupTimeout = 30 * time.Minute
	gitTimeout   = 3 * time.Minute
	execTimeout  = 2 * time.Minute
)

// prepare makes the box, clones the repository and runs the environment's
// setup script, once each.
func (l *live) prepare(ctx context.Context) error {
	l.setup.Lock()
	defer l.setup.Unlock()
	ws := l.snapshot()
	env, err := l.m.environment(ctx, ws.UserID, ws.EnvironmentID)
	if err != nil {
		return refuse("the workspace's environment no longer exists")
	}
	l.mu.Lock()
	b := l.box
	l.mu.Unlock()
	if b == nil {
		if b, err = l.m.openBox(ws, env); err != nil {
			return err
		}
		l.mu.Lock()
		l.box = b
		l.mu.Unlock()
	}
	if ws.Ready {
		return nil
	}
	emit := func(stream string) func([]byte) {
		sent := 0
		return func(p []byte) {
			if sent < 256<<10 {
				sent += len(p)
				l.log.add("log", map[string]string{"stream": stream, "text": string(p)})
			}
		}
	}
	if !ws.Cloned {
		l.status(StatusCreating, "cloning")
		if err := b.clone(ctx, ws, emit("clone")); err != nil {
			return err
		}
		ws = l.update(func(w *Workspace) { w.Cloned = true })
	}
	if strings.TrimSpace(env.SetupScript) != "" {
		l.status(StatusSetup, "running the setup script")
		sctx, cancel := context.WithTimeout(ctx, setupTimeout)
		defer cancel()
		_, code, _, err := b.run(sctx, 64<<10, emit("setup"), "/bin/sh", "-c", env.SetupScript)
		if err != nil {
			return refuse("setup script: %v", err)
		}
		if code != 0 {
			return refuse("the setup script failed with exit code %d", code)
		}
	}
	l.update(func(w *Workspace) { w.Ready = true })
	return nil
}

func (b *box) clone(ctx context.Context, ws Workspace, live func([]byte)) error {
	ctx, cancel := context.WithTimeout(ctx, cloneTimeout)
	defer cancel()
	// The checkout is empty or left half made by a clone that failed.
	if err := removeContents(b.repoDir); err != nil {
		return err
	}
	var script string
	var args []string
	if ws.Repo == "" {
		script = `set -e
git init -q -b main .
git commit -q --allow-empty -m "Start the workspace"
git update-ref refs/remotes/origin/main HEAD
git checkout -q -b "$1"
`
		args = []string{ws.Branch}
	} else {
		script = `set -e
git clone -- "$1" .
if git rev-parse -q --verify "refs/remotes/origin/$2" >/dev/null; then
  git checkout -q --no-track -b "$3" "refs/remotes/origin/$2"
elif git rev-parse -q --verify HEAD >/dev/null; then
  echo "branch $2 does not exist" >&2
  exit 1
else
  git checkout -q -b "$3"
fi
`
		url := strings.TrimRight(b.m.github.Web, "/") + "/" + ws.Repo + ".git"
		args = []string{url, ws.BaseBranch, ws.Branch}
	}
	_, code, _, err := b.run(ctx, 16<<10, live, append([]string{"/bin/sh", "-c", script, "clone"}, args...)...)
	if err != nil {
		return refuse("clone: %v", err)
	}
	if code != 0 {
		return refuse("cloning failed; see the log")
	}
	return nil
}

// removeContents empties dir but keeps it: it is a sandbox mount.
func removeContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := removeAll(dir + string(os.PathSeparator) + e.Name()); err != nil {
			return err
		}
	}
	return nil
}

// ready returns the box of a workspace whose checkout exists.
func (l *live) ready() (*box, Workspace, error) {
	ws := l.snapshot()
	l.mu.Lock()
	gone := l.deleted || l.ctx.Err() != nil
	l.mu.Unlock()
	if gone {
		return nil, ws, refuse("the workspace was closed")
	}
	if !ws.Cloned {
		return nil, ws, refuse("the workspace is not cloned yet")
	}
	l.mu.Lock()
	b := l.box
	l.mu.Unlock()
	if b != nil {
		return b, ws, nil
	}
	l.setup.Lock()
	defer l.setup.Unlock()
	l.mu.Lock()
	b = l.box
	l.mu.Unlock()
	if b != nil {
		return b, ws, nil
	}
	env, err := l.m.environment(l.ctx, ws.UserID, ws.EnvironmentID)
	if err != nil {
		return nil, ws, refuse("the workspace's environment no longer exists")
	}
	if b, err = l.m.openBox(ws, env); err != nil {
		return nil, ws, err
	}
	l.mu.Lock()
	l.box = b
	l.mu.Unlock()
	return b, ws, nil
}

// DiffFile is one changed file.
type DiffFile struct {
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Binary    bool   `json:"binary"`
}

// Diff is the checkout against its base branch, committed or not.
type Diff struct {
	Base      string     `json:"base"`
	Branch    string     `json:"branch"`
	Ahead     int        `json:"ahead"`
	Pushed    bool       `json:"pushed"`
	Files     []DiffFile `json:"files"`
	Patch     string     `json:"patch"`
	Truncated bool       `json:"truncated"`
}

const maxPatch = 1 << 20

// The index is copied so that untracked files can be listed in the diff
// without touching the checkout's own.
const diffScript = `set -e
base=$(git merge-base HEAD "refs/remotes/origin/$1" 2>/dev/null || git rev-parse -q --verify "refs/remotes/origin/$1" || git hash-object -t tree /dev/null)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
index=$(git rev-parse --git-path index)
[ ! -f "$index" ] || cp "$index" "$tmp/index"
export GIT_INDEX_FILE="$tmp/index"
git add -N -A . >/dev/null 2>&1 || true
opts="--no-ext-diff --no-textconv --no-color -M"
printf '%s' "$2"
git rev-list --count "refs/remotes/origin/$1..HEAD" 2>/dev/null || echo 0
printf '%s' "$2"
[ "$(git rev-parse -q --verify HEAD)" = "$(git rev-parse -q --verify "refs/remotes/origin/$3")" ] && echo yes || echo no
printf '%s' "$2"
git diff $opts --name-status -z "$base" --
printf '%s' "$2"
git diff $opts --numstat -z "$base" --
printf '%s' "$2"
git diff $opts "$base" -- | head -c ` + "1048577" + `
`

// Diff reports what the workspace changed.
func (l *live) Diff(ctx context.Context) (Diff, error) {
	d := Diff{Files: []DiffFile{}}
	b, ws, err := l.ready()
	if err != nil {
		return d, err
	}
	d.Base, d.Branch = ws.BaseBranch, ws.Branch
	nonce, err := crypto.RandomHex(16)
	if err != nil {
		return d, err
	}
	sep := "\n--s2a-" + nonce + "--\n"
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd, err := b.command("/bin/sh", "-c", diffScript, "diff", ws.BaseBranch, sep, ws.Branch)
	if err != nil {
		return d, err
	}
	out, errText := &head{max: 4 << 20}, &tail{max: 4 << 10}
	cmd.Stdout, cmd.Stderr = out, errText
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return d, err
	}
	stop := context.AfterFunc(ctx, func() { killGroup(cmd) })
	err = cmd.Wait()
	stop()
	if err != nil {
		return d, refuse("git diff failed: %s", lastLines(string(errText.buf), 3))
	}
	parts := strings.Split(string(out.buf), sep)
	if len(parts) != 6 {
		return d, refuse("the change list is too large to show")
	}
	d.Ahead, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
	d.Pushed = strings.TrimSpace(parts[2]) == "yes"
	d.Files = parseDiffFiles(parts[3], parts[4])
	d.Patch = parts[5]
	if len(d.Patch) > maxPatch {
		d.Patch, d.Truncated = d.Patch[:maxPatch], true
	}
	d.Patch = strings.ToValidUTF8(d.Patch, "�")
	return d, nil
}

// parseDiffFiles reads git's -z --name-status and --numstat outputs.
func parseDiffFiles(names, stats string) []DiffFile {
	files := []DiffFile{}
	byPath := map[string]int{}
	f := strings.Split(names, "\x00")
	for i := 0; i+1 < len(f); {
		code, p := f[i], f[i+1]
		i += 2
		d := DiffFile{Path: p, Status: "modified"}
		switch {
		case strings.HasPrefix(code, "A"):
			d.Status = "added"
		case strings.HasPrefix(code, "D"):
			d.Status = "deleted"
		case strings.HasPrefix(code, "R"), strings.HasPrefix(code, "C"):
			if i >= len(f) {
				return files
			}
			d.Status, d.OldPath, d.Path = "renamed", p, f[i]
			i++
		}
		byPath[d.Path] = len(files)
		files = append(files, d)
	}
	s := strings.Split(stats, "\x00")
	for i := 0; i < len(s); i++ {
		cols := strings.SplitN(s[i], "\t", 3)
		if len(cols) != 3 {
			continue
		}
		p := cols[2]
		if p == "" { // a rename: old and new follow
			if i+2 >= len(s) {
				break
			}
			p = s[i+2]
			i += 2
		}
		if j, ok := byPath[p]; ok {
			files[j].Binary = cols[0] == "-"
			files[j].Additions, _ = strconv.Atoi(cols[0])
			files[j].Deletions, _ = strconv.Atoi(cols[1])
		}
	}
	return files
}

// head keeps the first max bytes written to it.
type head struct {
	max int
	buf []byte
}

func (h *head) Write(p []byte) (int, error) {
	if n := h.max - len(h.buf); n > 0 {
		h.buf = append(h.buf, p[:min(n, len(p))]...)
	}
	return len(p), nil
}

// Commit records every change in the checkout.
func (l *live) Commit(ctx context.Context, message string) (string, error) {
	message = strings.TrimSpace(message)
	if message == "" || len(message) > 10<<10 {
		return "", refuse("write a commit message")
	}
	return l.gitAction(ctx, "commit", `set -e
git add -A
git commit -m "$1"
`, message)
}

// Push publishes the workspace's branch.
func (l *live) Push(ctx context.Context) (string, error) {
	ws := l.snapshot()
	if ws.Repo == "" {
		return "", refuse("a scratch workspace has no remote")
	}
	return l.gitAction(ctx, "push", `git push -u origin "HEAD:refs/heads/$1"`, ws.Branch)
}

func (l *live) gitAction(ctx context.Context, action, script string, args ...string) (string, error) {
	b, _, err := l.ready()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	out, code, _, err := b.run(ctx, 8<<10, nil, append([]string{"/bin/sh", "-c", script, action}, args...)...)
	if err != nil {
		return "", err
	}
	out = strings.TrimSpace(strings.ToValidUTF8(out, "�"))
	l.log.add("git", map[string]any{"action": action, "ok": code == 0, "detail": out})
	if code != 0 {
		return out, refuse("git %s failed: %s", action, lastLines(out, 4))
	}
	return out, nil
}

// Exec runs one command for the user in the checkout.
func (l *live) Exec(ctx context.Context, command string) (string, int, bool, error) {
	if strings.TrimSpace(command) == "" || len(command) > 16<<10 {
		return "", 0, false, refuse("write a command")
	}
	b, _, err := l.ready()
	if err != nil {
		return "", 0, false, err
	}
	l.mu.Lock()
	l.lastActive = time.Now()
	l.mu.Unlock()
	release, ok := l.m.execs.try(l.userID, maxExecs)
	if !ok {
		return "", 0, false, refuse("%d commands are already running; wait for one to finish", maxExecs)
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	out, code, cut, err := b.run(ctx, 256<<10, nil, "/bin/bash", "-c", command)
	if errors.Is(err, context.DeadlineExceeded) {
		return strings.ToValidUTF8(out, "�") + "\n(stopped after " + execTimeout.String() + ")", 124, cut, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return strings.ToValidUTF8(out, "�"), code, cut, nil
}

// Entry is a file or folder of the checkout.
type Entry struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
}

// File is one file's content.
type File struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
	Size      int64  `json:"size"`
}

const (
	maxFile    = 512 << 10
	maxEntries = 2000
)

// openInRepo opens a path of the checkout without ever leaving it, through
// any symlink the tenant made.
func (l *live) openInRepo(p string) (*os.File, string, error) {
	clean := strings.TrimPrefix(path.Clean("/"+p), "/")
	if clean == "" {
		clean = "."
	}
	root, err := os.OpenRoot(l.m.dir(l.snapshot().ID) + "/repo")
	if err != nil {
		return nil, clean, refuse("the workspace is not cloned yet")
	}
	defer root.Close()
	// O_NONBLOCK: opening a tenant's FIFO must not hang.
	f, err := root.OpenFile(clean, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, clean, refuse("cannot open %s", clean)
	}
	return f, clean, nil
}

// Files lists a folder of the checkout.
func (l *live) Files(p string) ([]Entry, error) {
	f, _, err := l.openInRepo(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(maxEntries)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, refuse("not a folder")
	}
	out := []Entry{}
	for _, e := range entries {
		if e.Name() == ".git" {
			continue
		}
		en := Entry{Name: e.Name(), Dir: e.IsDir()}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			en.Size = info.Size()
		}
		out = append(out, en)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// File reads one file of the checkout.
func (l *live) File(p string) (File, error) {
	f, clean, err := l.openInRepo(p)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode().Type() != fs.FileMode(0) {
		return File{}, refuse("%s is not a regular file", clean)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return File{}, refuse("cannot read %s", clean)
	}
	out := File{Path: clean, Size: info.Size()}
	if len(data) > maxFile {
		data, out.Truncated = data[:maxFile], true
		for len(data) > 0 && !utf8.RuneStart(data[len(data)-1]) {
			data = data[:len(data)-1]
		}
		if len(data) > 0 {
			data = data[:len(data)-1]
		}
	}
	if !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
		out.Binary = true
		return out, nil
	}
	out.Content = string(data)
	return out, nil
}
