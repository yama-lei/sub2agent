package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/bayma888/sub2agent/internal/crypto"
)

var (
	// ErrUserNotFound is a user id the store does not have.
	ErrUserNotFound = errors.New("controlplane: user not found")
	// ErrEmailTaken is an email another user already signs in with.
	ErrEmailTaken = errors.New("controlplane: that email belongs to another user")
	// ErrNameTaken is a name another user already has.
	ErrNameTaken = errors.New("controlplane: that name belongs to another user")
)

// NewUserParams describes a user to create. Email and PasswordHash may be
// empty: such a user can't sign in to the portal until they are set.
type NewUserParams struct {
	Name         string
	Email        string
	PasswordHash string // from package password
	// MustChangePassword marks PasswordHash as a one-time password.
	MustChangePassword bool
	Role               string // "admin" or "user" (default)
	AllowedAgents      []string
	DailyBudgetUSD     float64
}

// CheckName says why a user name can't be used. Names sign in too, so
// one can't look like an email (or be mistaken for another user's).
func CheckName(name string) error {
	switch {
	case name == "":
		return errors.New("a user needs a name")
	case len(name) > 64:
		return errors.New("a name is at most 64 characters")
	case strings.ContainsAny(name, "@ \t\r\n"):
		return errors.New("a name has no spaces or @")
	}
	return nil
}

// CheckEmail returns the email in the form it is stored and signed in
// with (lower case), or why it isn't an email. "" stays "" (no email).
func CheckEmail(email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return "", nil
	}
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || len(email) > 254 || !strings.Contains(email[strings.LastIndex(email, "@"):], ".") {
		return "", fmt.Errorf("%q isn't an email address", email)
	}
	return email, nil
}

func checkRole(role string) (string, error) {
	switch role {
	case "":
		return "user", nil
	case "admin", "user":
		return role, nil
	}
	return "", fmt.Errorf("controlplane: unknown role %q", role)
}

// NewUser creates a user, without an API key, and returns its id.
func (p *SQLiteProvider) NewUser(ctx context.Context, in NewUserParams) (string, error) {
	in.Name = strings.TrimSpace(in.Name)
	if err := CheckName(in.Name); err != nil {
		return "", err
	}
	email, err := CheckEmail(in.Email)
	if err != nil {
		return "", err
	}
	role, err := checkRole(in.Role)
	if err != nil {
		return "", err
	}
	if in.DailyBudgetUSD < 0 {
		return "", errors.New("the daily budget can't be negative")
	}
	if in.AllowedAgents == nil {
		in.AllowedAgents = []string{}
	}
	agentsJSON, err := json.Marshal(in.AllowedAgents)
	if err != nil {
		return "", err
	}
	uid, err := crypto.RandomHex(8)
	if err != nil {
		return "", err
	}
	_, err = p.db.ExecContext(ctx,
		`INSERT INTO users(id, name, email, password_hash, must_change_password, role, status, allowed_agents, daily_budget_usd, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, 'active', ?, ?, ?)`,
		uid, in.Name, email, in.PasswordHash, in.MustChangePassword, role, string(agentsJSON), in.DailyBudgetUSD, time.Now().Unix())
	if err != nil {
		return "", uniqueErr(err)
	}
	return uid, nil
}

// uniqueErr names the field a UNIQUE constraint refused.
func uniqueErr(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "UNIQUE") && strings.Contains(msg, "users.email"):
		return ErrEmailTaken
	case strings.Contains(msg, "UNIQUE") && strings.Contains(msg, "users.name"):
		return ErrNameTaken
	}
	return err
}

// UserLogin finds the user who signs in as login: an email, or else a
// user name. It returns their id, status and password hash ("" when they
// have none); ErrUserNotFound when nobody does.
func (p *SQLiteProvider) UserLogin(ctx context.Context, login string) (id, status, hash string, err error) {
	login = strings.TrimSpace(login)
	if login == "" {
		return "", "", "", ErrUserNotFound
	}
	err = p.db.QueryRowContext(ctx,
		`SELECT id, status, password_hash FROM users WHERE (email = ? AND email != '') OR name = ?
		 ORDER BY email = ? DESC LIMIT 1`, strings.ToLower(login), login, strings.ToLower(login)).Scan(&id, &status, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", ErrUserNotFound
	}
	return id, status, hash, err
}

// PasswordHash is a user's password hash ("" when they have none).
func (p *SQLiteProvider) PasswordHash(ctx context.Context, userID string) (string, error) {
	var hash string
	err := p.db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUserNotFound
	}
	return hash, err
}

// SetPasswordHash replaces a user's password hash. oneTime marks it as a
// one-time password the user must replace at their next sign-in.
func (p *SQLiteProvider) SetPasswordHash(ctx context.Context, userID, hash string, oneTime bool) error {
	return p.updateUser(ctx, userID, `password_hash = ?, must_change_password = ?`, hash, oneTime)
}

// UserCount is how many users there are.
func (p *SQLiteProvider) UserCount(ctx context.Context) (int, error) {
	var n int
	err := p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// UpdateUserParams changes the fields that are set.
type UpdateUserParams struct {
	Email          *string
	Role           *string
	Status         *string // "active" or "disabled"
	AllowedAgents  *[]string
	DailyBudgetUSD *float64
}

// UpdateUser changes a user's sign-in email, role, status, agents or
// budget. A disabled user's keys and portal sessions stop working.
func (p *SQLiteProvider) UpdateUser(ctx context.Context, userID string, in UpdateUserParams) error {
	var sets []string
	var args []any
	if in.Email != nil {
		email, err := CheckEmail(*in.Email)
		if err != nil {
			return err
		}
		sets, args = append(sets, "email = ?"), append(args, email)
	}
	if in.Role != nil {
		role, err := checkRole(*in.Role)
		if err != nil {
			return err
		}
		sets, args = append(sets, "role = ?"), append(args, role)
	}
	if in.Status != nil {
		if *in.Status != "active" && *in.Status != "disabled" {
			return errors.New("status is active or disabled")
		}
		sets, args = append(sets, "status = ?"), append(args, *in.Status)
	}
	if in.AllowedAgents != nil {
		list := *in.AllowedAgents
		if list == nil {
			list = []string{}
		}
		b, err := json.Marshal(list)
		if err != nil {
			return err
		}
		sets, args = append(sets, "allowed_agents = ?"), append(args, string(b))
	}
	if in.DailyBudgetUSD != nil {
		if *in.DailyBudgetUSD < 0 {
			return errors.New("the daily budget can't be negative")
		}
		sets, args = append(sets, "daily_budget_usd = ?"), append(args, *in.DailyBudgetUSD)
	}
	if len(sets) == 0 {
		_, err := p.User(ctx, userID)
		if errors.Is(err, ErrUnauthorized) {
			return ErrUserNotFound
		}
		return err
	}
	return p.updateUser(ctx, userID, strings.Join(sets, ", "), args...)
}

func (p *SQLiteProvider) updateUser(ctx context.Context, userID, set string, args ...any) error {
	res, err := p.db.ExecContext(ctx, `UPDATE users SET `+set+` WHERE id = ?`, append(args, userID)...)
	if err != nil {
		return uniqueErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// FindUser resolves a user id, name or email to the user's id.
func (p *SQLiteProvider) FindUser(ctx context.Context, ref string) (string, error) {
	var id string
	err := p.db.QueryRowContext(ctx, `SELECT id FROM users WHERE id = ? OR name = ? OR (email = ? AND email != '') LIMIT 1`,
		ref, ref, strings.ToLower(ref)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUserNotFound
	}
	return id, err
}

// FirstAdmin makes the admin "admin" when there are no users at all (a
// fresh database), and reports whether it did. Any existing user, admin
// or not, means the server was set up already and nothing is made.
func (p *SQLiteProvider) FirstAdmin(ctx context.Context, email, hash string, oneTime bool) (bool, error) {
	email, err := CheckEmail(email)
	if err != nil {
		return false, err
	}
	uid, err := crypto.RandomHex(8)
	if err != nil {
		return false, err
	}
	res, err := p.db.ExecContext(ctx,
		`INSERT INTO users(id, name, email, password_hash, must_change_password, role, status, allowed_agents, daily_budget_usd, created_at)
		 SELECT ?, 'admin', ?, ?, ?, 'admin', 'active', '[]', 0, ? WHERE NOT EXISTS (SELECT 1 FROM users)`,
		uid, email, hash, oneTime, time.Now().Unix())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
