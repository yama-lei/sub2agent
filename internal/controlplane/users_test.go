package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/bayma888/sub2agent/internal/crypto"
	_ "modernc.org/sqlite"
)

func openTest(t *testing.T, path string) *SQLiteProvider {
	t.Helper()
	box, _ := crypto.NewBox(make([]byte, 32))
	p, err := OpenSQLite(path, box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// Users sign in by email in any case, or by name; two users can't share
// an email, and a name can't pass for an email.
func TestUserSignsInByEmailOrName(t *testing.T) {
	p := openTest(t, filepath.Join(t.TempDir(), "db.sqlite"))
	ctx := context.Background()
	id, err := p.NewUser(ctx, NewUserParams{Name: "alice", Email: " Alice@Example.com ", PasswordHash: "h", MustChangePassword: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{"alice@example.com", "ALICE@example.COM", "alice"} {
		got, status, hash, err := p.UserLogin(ctx, login)
		if err != nil || got != id || status != "active" || hash != "h" {
			t.Fatalf("login %q = %q %q %q %v", login, got, status, hash, err)
		}
	}
	if _, _, _, err := p.UserLogin(ctx, "bob@example.com"); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("unknown = %v", err)
	}
	u, _ := p.User(ctx, id)
	if u.Email != "alice@example.com" || !u.HasPassword || !u.MustChangePassword || u.Role != "user" {
		t.Fatalf("user = %+v", u)
	}
	if _, err := p.NewUser(ctx, NewUserParams{Name: "alice2", Email: "ALICE@example.com"}); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("same email = %v", err)
	}
	if _, err := p.NewUser(ctx, NewUserParams{Name: "alice"}); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("same name = %v", err)
	}
	for _, bad := range []NewUserParams{{Name: "bob@example.com"}, {Name: "b o b"}, {Name: "bob", Email: "not an email"}, {Name: "bob", Email: "bob@localhost"}, {Name: "bob", Role: "root"}} {
		if _, err := p.NewUser(ctx, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	// Users without an email (made before emails) don't clash on "".
	if _, err := p.NewUser(ctx, NewUserParams{Name: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.NewUser(ctx, NewUserParams{Name: "y"}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := p.UserLogin(ctx, ""); !errors.Is(err, ErrUserNotFound) {
		t.Fatal("an empty login found a user without an email")
	}
	if err := p.SetPasswordHash(ctx, id, "h2", false); err != nil {
		t.Fatal(err)
	}
	if u, _ := p.User(ctx, id); u.MustChangePassword {
		t.Fatal("still must change")
	}
	off, email := "disabled", "a@example.org"
	if err := p.UpdateUser(ctx, id, UpdateUserParams{Status: &off, Email: &email}); err != nil {
		t.Fatal(err)
	}
	if _, status, _, _ := p.UserLogin(ctx, "a@example.org"); status != "disabled" {
		t.Fatalf("status = %q", status)
	}
	if err := p.UpdateUser(ctx, "nobody", UpdateUserParams{Status: &off}); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("update nobody = %v", err)
	}
}

// A database from before emails and passwords opens, keeps its users
// and their keys, and their names still find them.
func TestDatabaseFromBeforePasswordsOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, status TEXT NOT NULL DEFAULT 'active',
		allowed_agents TEXT NOT NULL DEFAULT '[]', daily_budget_usd REAL NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
		INSERT INTO users(id, name, created_at) VALUES('u1', 'rayama', 1), ('u2', 'verify', 2);`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	p := openTest(t, path)
	ctx := context.Background()
	if n, _ := p.UserCount(ctx); n != 2 {
		t.Fatalf("users = %d", n)
	}
	id, _, hash, err := p.UserLogin(ctx, "rayama")
	if err != nil || id != "u1" || hash != "" {
		t.Fatalf("rayama = %q %q %v", id, hash, err)
	}
	if id, _ := p.FindUser(ctx, "verify"); id != "u2" {
		t.Fatalf("find = %q", id)
	}
}

// The first admin is made on a fresh database only, once.
func TestFirstAdminOnlyOnEmptyDatabase(t *testing.T) {
	p := openTest(t, filepath.Join(t.TempDir(), "db.sqlite"))
	ctx := context.Background()
	made, err := p.FirstAdmin(ctx, "Boss@Example.com", "h", true)
	if err != nil || !made {
		t.Fatalf("first = %v %v", made, err)
	}
	if made, _ := p.FirstAdmin(ctx, "", "h2", false); made {
		t.Fatal("made a second first admin")
	}
	id, _, hash, err := p.UserLogin(ctx, "boss@example.com")
	u, _ := p.User(ctx, id)
	if err != nil || hash != "h" || u.Name != "admin" || u.Role != "admin" || !u.MustChangePassword {
		t.Fatalf("admin = %+v %q %v", u, hash, err)
	}

	q := openTest(t, filepath.Join(t.TempDir(), "db2.sqlite"))
	if _, _, err := q.CreateUser(ctx, "someone", nil, 0); err != nil {
		t.Fatal(err)
	}
	if made, _ := q.FirstAdmin(ctx, "", "h", true); made {
		t.Fatal("made a first admin on a database with users")
	}
}
