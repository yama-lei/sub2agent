package server

// A cloud workspace has no transcript key, yet its conversation has to
// survive the agent process. The gateway keeps the CLI's own history folder
// for it in a server directory no sandbox sees: put into the account home
// before the CLI starts, taken back after it exits.

import (
	"context"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

const maxKeptHistory = 128 << 20

type keepKey struct{}

// withHistory marks a request whose session keeps its history in dir.
func withHistory(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, keepKey{}, dir)
}

type askKey struct{}

// withAsking marks a request whose session must ask before each action,
// whatever starting mode the user set for their agents.
func withAsking(ctx context.Context) context.Context {
	return context.WithValue(ctx, askKey{}, true)
}

func mustAsk(ctx context.Context) bool {
	ask, _ := ctx.Value(askKey{}).(bool)
	return ask
}

func historyFrom(ctx context.Context) string {
	dir, _ := ctx.Value(keepKey{}).(string)
	return dir
}

// claimHistory ends the session still holding dir, if any, and waits until
// its history is saved.
func (g *Gateway) claimHistory(dir string) {
	g.mu.Lock()
	prev := g.keepers[dir]
	g.mu.Unlock()
	if prev == nil {
		return
	}
	prev.Shutdown(controlplane.ReleaseNormal)
	select {
	case <-prev.historySaved:
	case <-time.After(15 * time.Second):
		log.Printf("session %s: its history was not saved in time", prev.id)
	}
}

// restoreHistory fills the account home's history folder from s.keep.
func (s *Session) restoreHistory() error {
	if s.keep == "" {
		return nil
	}
	if _, err := os.Stat(s.keep); os.IsNotExist(err) {
		return nil
	}
	return copyFiles(s.keep, ".", s.historyDir)
}

// saveHistory takes the history folder back once the CLI is gone.
func (s *Session) saveHistory() {
	if s.keep == "" {
		return
	}
	defer func() {
		s.gw.mu.Lock()
		if s.gw.keepers[s.keep] == s {
			delete(s.gw.keepers, s.keep)
		}
		s.gw.mu.Unlock()
		close(s.historySaved)
	}()
	rel, err := filepath.Rel(s.accountHome, s.historyDir)
	if err != nil {
		return
	}
	// A workspace deleted meanwhile must not come back.
	if _, err := os.Stat(filepath.Dir(s.keep)); err != nil {
		return
	}
	tmp := s.keep + ".new"
	_ = os.RemoveAll(tmp)
	err = copyFiles(s.accountHome, filepath.ToSlash(rel), tmp)
	if err == nil {
		if _, serr := os.Stat(tmp); serr != nil {
			return // the CLI wrote no history
		}
		if err = os.RemoveAll(s.keep); err == nil {
			err = os.Rename(tmp, s.keep)
		}
	}
	if err != nil {
		log.Printf("session %s: keeping its history: %v", s.id, err)
		_ = os.RemoveAll(tmp)
	}
}

// copyFiles copies the regular files of root/sub into dst. It never leaves
// root: the CLI could have left a symlink anywhere in its home.
func copyFiles(root, sub, dst string) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	total := int64(0)
	return fs.WalkDir(r.FS(), sub, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == sub && os.IsNotExist(err) {
				return fs.SkipAll
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		in, err := r.OpenFile(filepath.FromSlash(p), os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer in.Close()
		info, err := in.Stat()
		if err != nil || !info.Mode().IsRegular() || total+info.Size() > maxKeptHistory {
			return err
		}
		rel, err := filepath.Rel(filepath.FromSlash(sub), filepath.FromSlash(p))
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}
		n, err := io.Copy(out, io.LimitReader(in, info.Size()))
		total += n
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		return err
	})
}
