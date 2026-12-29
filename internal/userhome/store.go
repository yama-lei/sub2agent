// Package userhome keeps every user's virtual home: their own agent
// settings, instructions, skills and plugins, in the layout each harness
// uses in a real home (dev-docs/spec.md §13.18). It is never a CLI's $HOME;
// Load picks out what a session may use.
package userhome

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

const (
	MaxFile  = 1 << 20
	maxFiles = 4000
	maxTotal = 64 << 20
)

var (
	userRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ErrNotFound is returned for a file or folder the home does not have.
var ErrNotFound = errors.New("no such file")

// Store holds the homes of all users.
type Store struct {
	root string
	mu   sync.RWMutex
}

// Open returns the store below dataDir.
func Open(dataDir string) (*Store, error) {
	root := filepath.Join(dataDir, "homes")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

// Home is one user's virtual home.
type Home struct {
	s   *Store
	dir string
}

// For returns a user's home. It need not exist yet.
func (s *Store) For(userID string) (*Home, error) {
	if !userRe.MatchString(userID) {
		return nil, errors.New("invalid user id")
	}
	return &Home{s: s, dir: filepath.Join(s.root, userID)}, nil
}

// open returns the home's directory, or nil when there is none.
func (h *Home) open() (*os.Root, error) {
	r, err := os.OpenRoot(h.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return r, err
}

// File is one file of a home.
type File struct {
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// instructionFiles are the user's instructions, by agent.
var instructionFiles = map[string]string{
	"claude":   ".claude/CLAUDE.md",
	"codex":    ".codex/AGENTS.md",
	"pi":       ".pi/agent/AGENTS.md",
	"omp":      ".omp/agent/AGENTS.md",
	"opencode": ".config/opencode/AGENTS.md",
	"agy":      ".gemini/GEMINI.md",
}

// folderRoots hold one folder per skill or plugin.
var folderRoots = []string{".agents/skills/", ".claude/skills/", ".codex/skills/", pluginRoot}

const pluginRoot = ".agents/plugins/"

var claudePrompts = []string{".claude/commands/", ".claude/agents/", ".claude/rules/"}

// folderOf splits a path below a skill or plugin root into that folder and
// the rest, which is empty for the folder itself.
func folderOf(p string) (dir, rest string, ok bool) {
	for _, root := range folderRoots {
		if below, found := strings.CutPrefix(p, root); found {
			name, rest, _ := strings.Cut(below, "/")
			return root + name, rest, nameRe.MatchString(name)
		}
	}
	return "", "", false
}

// checkPath refuses every place no agent reads from.
func checkPath(p string) error {
	if _, ok := syncpolicy.CleanRel(p); !ok || strings.Count(p, "/") > 12 {
		return fmt.Errorf("%q is not a valid path", p)
	}
	if p == PermissionsFile {
		return nil
	}
	for _, f := range settingsFiles {
		if p == f {
			return nil
		}
	}
	for _, f := range instructionFiles {
		if p == f {
			return nil
		}
	}
	for _, d := range claudePrompts {
		if strings.HasPrefix(p, d) && strings.HasSuffix(p, ".md") {
			return nil
		}
	}
	if _, rest, ok := folderOf(p); ok && rest != "" {
		return nil
	}
	return fmt.Errorf("%s is not a file any agent here reads", p)
}

func list(r *os.Root, dir string) ([]File, error) {
	var out []File
	err := fs.WalkDir(r.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, File{Path: p, Size: fi.Size(), Modified: fi.ModTime()})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, err
}

// List returns every file of the home.
func (h *Home) List() ([]File, error) {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	r, err := h.open()
	if r == nil {
		return []File{}, err
	}
	defer r.Close()
	return list(r, ".")
}

func readFile(r *os.Root, p string) ([]byte, error) {
	fi, err := r.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > MaxFile {
		return nil, fmt.Errorf("%s is not a readable file", p)
	}
	f, err := r.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, MaxFile))
}

// Read returns one file.
func (h *Home) Read(p string) ([]byte, error) {
	if err := checkPath(p); err != nil {
		return nil, err
	}
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	return h.read(p)
}

func (h *Home) read(p string) ([]byte, error) {
	r, err := h.open()
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, ErrNotFound
	}
	defer r.Close()
	return readFile(r, p)
}

// Write stores one file and says which of its parts agents will not use.
func (h *Home) Write(p string, data []byte) ([]string, error) {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return h.write(p, data)
}

func (h *Home) write(p string, data []byte) ([]string, error) {
	if err := checkPath(p); err != nil {
		return nil, err
	}
	notes, err := checkFile(p, data)
	if err != nil {
		return nil, err
	}
	return notes, h.put(map[string][]byte{p: data}, "")
}

// Import replaces the skill or plugin folder dir with files, whose names are
// relative to it.
func (h *Home) Import(dir string, files map[string][]byte) error {
	if _, rest, ok := folderOf(dir); !ok || rest != "" {
		return fmt.Errorf("%q is not a skill or plugin folder; its name may have letters, digits, '.', '_' and '-'", dir)
	}
	if strings.HasPrefix(dir, pluginRoot) {
		if len(files) == 0 {
			return errors.New("the plugin has no files")
		}
	} else if _, ok := files["SKILL.md"]; !ok {
		return errors.New("a skill needs a SKILL.md at the top of its folder")
	}
	all := make(map[string][]byte, len(files))
	for name, data := range files {
		p := dir + "/" + name
		if err := checkPath(p); err != nil {
			return err
		}
		all[p] = data
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return h.put(all, dir)
}

// put writes files, after removing the folder they replace, if any. Limits
// are checked before anything changes.
func (h *Home) put(files map[string][]byte, replaces string) error {
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return err
	}
	r, err := os.OpenRoot(h.dir)
	if err != nil {
		return err
	}
	defer r.Close()
	have, err := list(r, ".")
	if err != nil {
		return err
	}
	count, total := len(files), int64(0)
	for p, data := range files {
		if len(data) > MaxFile {
			return fmt.Errorf("%s is larger than 1 MiB", p)
		}
		total += int64(len(data))
	}
	for _, f := range have {
		if _, over := files[f.Path]; !over && (replaces == "" || !strings.HasPrefix(f.Path, replaces+"/")) {
			count++
			total += f.Size
		}
	}
	if count > maxFiles || total > maxTotal {
		return fmt.Errorf("a home holds at most %d files and %d MiB", maxFiles, maxTotal>>20)
	}
	if replaces == "" {
		for p, data := range files {
			if err := replaceFile(r, p, data); err != nil {
				return err
			}
		}
		return nil
	}
	// A folder is built aside and swapped in whole.
	tag, err := crypto.RandomHex(8)
	if err != nil {
		return err
	}
	stage := ".import-" + tag
	defer r.RemoveAll(stage)
	for p, data := range files {
		if err := replaceFile(r, stage+strings.TrimPrefix(p, replaces), data); err != nil {
			return err
		}
	}
	if err := r.MkdirAll(path.Dir(replaces), 0o700); err != nil {
		return err
	}
	if err := r.RemoveAll(replaces); err != nil {
		return err
	}
	return r.Rename(stage, replaces)
}

func replaceFile(r *os.Root, p string, data []byte) error {
	if err := r.MkdirAll(path.Dir(p), 0o700); err != nil {
		return err
	}
	tag, err := crypto.RandomHex(8)
	if err != nil {
		return err
	}
	tmp := path.Join(path.Dir(p), ".tmp-"+tag)
	if err := r.WriteFile(tmp, data, 0o600); err != nil {
		_ = r.Remove(tmp)
		return err
	}
	if err := r.Rename(tmp, p); err != nil {
		_ = r.Remove(tmp)
		return err
	}
	return nil
}

// Delete removes one file, or a whole skill or plugin folder.
func (h *Home) Delete(p string) error {
	_, rest, folder := folderOf(p)
	if folder = folder && rest == ""; !folder {
		if err := checkPath(p); err != nil {
			return err
		}
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	r, err := h.open()
	if err != nil {
		return err
	}
	if r == nil {
		return ErrNotFound
	}
	defer r.Close()
	if _, err := r.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	if folder {
		return r.RemoveAll(p)
	}
	return r.Remove(p)
}
