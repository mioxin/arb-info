// Package access implements registration by invitation, password login
// with sessions, platform API keys, independent grants, personal settings
// and the access audit (docs/decisions/access.md). Every credential check
// reads PostgreSQL, so a committed revocation holds on every API replica.
package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/access/accessdb"
)

// Roles and grants.
const (
	RoleAdmin  = "admin"
	RoleMember = "member"

	GrantAPI     = "api"
	GrantBot     = "bot"
	GrantChannel = "channel"

	ScopeRead     = "read"
	ScopeSettings = "settings"
)

// Errors returned to the HTTP layer. Anything else is a storage failure.
var (
	ErrUnauthorized = errors.New("access: invalid credentials")
	ErrForbidden    = errors.New("access: not permitted")
	ErrNotFound     = errors.New("access: not found")
	ErrInvalid      = errors.New("access: invalid request")
	ErrInvitation   = errors.New("access: invitation is not usable")
	ErrUsername     = errors.New("access: username is taken")
	ErrLimit        = errors.New("access: limit reached")
	ErrLastAdmin    = errors.New("access: the last active admin cannot be disabled")
	ErrBusy         = errors.New("access: password hashing is saturated")
)

// Config tunes the service; zero fields take the documented defaults.
type Config struct {
	Argon2       Argon2Params
	HashSlots    int           // concurrent Argon2 computations, default 2
	HashWait     time.Duration // wait for a hashing slot, default 2s (under the 3s write timeout)
	SessionTTL   time.Duration // default 12h
	MaxKeys      int           // active keys per user, default 10
	QueryTimeout time.Duration // credential checks, default 1s
	// OpTimeout bounds every other database operation, transactions
	// included, so a frozen database cannot pin requests and pool
	// connections; default 2s.
	OpTimeout time.Duration
}

func (c Config) withDefaults() Config {
	if c.Argon2 == (Argon2Params{}) {
		c.Argon2 = DefaultArgon2
	}
	if c.HashSlots <= 0 {
		c.HashSlots = 2
	}
	if c.HashWait <= 0 {
		c.HashWait = 2 * time.Second
	}
	if c.SessionTTL <= 0 {
		c.SessionTTL = 12 * time.Hour
	}
	if c.MaxKeys <= 0 {
		c.MaxKeys = 10
	}
	if c.QueryTimeout <= 0 {
		c.QueryTimeout = time.Second
	}
	if c.OpTimeout <= 0 {
		c.OpTimeout = 2 * time.Second
	}
	return c
}

// MaxInvitationTTL bounds invitation lifetime (spec §6).
const MaxInvitationTTL = 7 * 24 * time.Hour

var usernamePattern = regexp.MustCompile(`^[a-z0-9._-]{3,32}$`)

// Password length bounds in bytes.
const (
	minPassword = 12
	maxPassword = 128
)

// loginShaped reports whether a login attempt can match any account: the
// lowercased username fits the pattern and the password is not over
// maxPassword. Other attempts are refused before hashing or rate-limit
// bookkeeping, so they cost neither CPU nor limiter memory.
func loginShaped(username, password string) bool {
	return usernamePattern.MatchString(strings.ToLower(username)) && len(password) <= maxPassword
}

// Service is the access domain over PostgreSQL.
type Service struct {
	pool  *pgxpool.Pool
	q     *accessdb.Queries
	cfg   Config
	slots chan struct{}
	dummy string
}

// NewService binds the pool.
func NewService(pool *pgxpool.Pool, cfg Config) *Service {
	cfg = cfg.withDefaults()
	return &Service{
		pool:  pool,
		q:     accessdb.New(pool),
		cfg:   cfg,
		slots: make(chan struct{}, cfg.HashSlots),
		// Unknown users are verified against this hash, so a login costs the
		// same whether the account exists or not.
		dummy: HashPassword("dummy password for timing", cfg.Argon2),
	}
}

// Kind tells how a principal authenticated.
type Kind int

// Credential kinds.
const (
	KindSession Kind = iota + 1
	KindKey
)

// Principal is an authenticated caller.
type Principal struct {
	UserID     pgtype.UUID
	Username   string
	Role       string
	Kind       Kind
	Credential pgtype.UUID // session_id or key_id
	Grants     []string
	Scopes     []string // key scopes; empty for sessions
	Preset     string   // saved settings, empty when none
	Size       string
}

// HasGrant reports an access grant.
func (p Principal) HasGrant(g string) bool { return slices.Contains(p.Grants, g) }

// HasScope reports a key scope; sessions carry every scope.
func (p Principal) HasScope(s string) bool {
	return p.Kind == KindSession || slices.Contains(p.Scopes, s)
}

// Authenticate resolves a presented session token or key. ErrUnauthorized
// means the credential is unknown, revoked or expired; any other error means
// the check could not run.
func (s *Service) Authenticate(ctx context.Context, kind Kind, token string) (Principal, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.QueryTimeout)
	defer cancel()
	switch kind {
	case KindSession:
		h, ok := secretHash(SessionPrefix, token)
		if !ok {
			return Principal{}, ErrUnauthorized
		}
		row, err := s.q.PrincipalBySession(ctx, h)
		if err != nil {
			return Principal{}, notFoundAs(err, ErrUnauthorized)
		}
		return Principal{
			UserID: row.UserID, Username: row.Username, Role: row.Role, Kind: KindSession,
			Credential: row.CredentialID, Grants: row.Grants,
			Preset: row.PresetVersion.String, Size: row.RequestedQuote.String,
		}, nil
	case KindKey:
		h, ok := secretHash(KeyPrefix, token)
		if !ok {
			return Principal{}, ErrUnauthorized
		}
		row, err := s.q.PrincipalByKey(ctx, h)
		if err != nil {
			return Principal{}, notFoundAs(err, ErrUnauthorized)
		}
		if row.Touch {
			// Usage time is informational: a failed write does not fail the request.
			_ = s.q.TouchKey(ctx, row.CredentialID)
		}
		return Principal{
			UserID: row.UserID, Username: row.Username, Role: row.Role, Kind: KindKey,
			Credential: row.CredentialID, Grants: row.Grants, Scopes: row.Scopes,
			Preset: row.PresetVersion.String, Size: row.RequestedQuote.String,
		}, nil
	}
	return Principal{}, ErrUnauthorized
}

// Register consumes an invitation and creates the account with the
// invitation's role and grants in one transaction.
func (s *Service) Register(ctx context.Context, invitation, username, password string) (pgtype.UUID, error) {
	username = strings.ToLower(username)
	if !usernamePattern.MatchString(username) || len(password) < minPassword || len(password) > maxPassword {
		return pgtype.UUID{}, ErrInvalid
	}
	h, ok := secretHash(InvitationPrefix, invitation)
	if !ok {
		return pgtype.UUID{}, ErrInvitation
	}
	// A cheap check first, so garbage invitations cost no hashing; the
	// conditional update below stays the authority.
	if err := s.op(ctx, func(ctx context.Context) error {
		_, err := s.q.InvitationUsable(ctx, h)
		return notFoundAs(err, ErrInvitation)
	}); err != nil {
		return pgtype.UUID{}, err
	}
	encoded, err := s.hash(ctx, password)
	if err != nil {
		return pgtype.UUID{}, err
	}
	var userID pgtype.UUID
	err = s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		inv, err := q.ConsumeInvitation(ctx, h)
		if err != nil {
			return notFoundAs(err, ErrInvitation)
		}
		userID, err = q.InsertUser(ctx, accessdb.InsertUserParams{Username: username, PasswordHash: encoded, Role: inv.Role})
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return ErrUsername
			}
			return err
		}
		if err := q.SetInvitationConsumer(ctx, accessdb.SetInvitationConsumerParams{InvitationID: inv.InvitationID, ConsumedBy: userID}); err != nil {
			return err
		}
		if err := q.InsertGrants(ctx, accessdb.InsertGrantsParams{UserID: userID, Scopes: inv.Grants}); err != nil {
			return err
		}
		return audit(ctx, q, userID, "user.register", userID.String(),
			map[string]any{"invitation_id": inv.InvitationID.String(), "role": inv.Role, "grants": inv.Grants})
	})
	return userID, err
}

// Session is a freshly issued session token; Token is shown once.
type Session struct {
	Token     string
	ExpiresAt time.Time
}

// Login verifies the password and opens a session. Unknown and known
// users cost the same Argon2 work. Repeated failures are limited per
// username and client by the caller, not per account, so nobody can lock
// another user out.
func (s *Service) Login(ctx context.Context, username, password string) (Session, error) {
	if !loginShaped(username, password) {
		return Session{}, ErrUnauthorized // no account can match: nothing to hide
	}
	username = strings.ToLower(username)
	var row accessdb.UserForLoginRow
	err := s.op(ctx, func(ctx context.Context) error {
		var err error
		row, err = s.q.UserForLogin(ctx, username)
		return err
	})
	known := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Session{}, err
	}
	encoded := s.dummy
	if known {
		encoded = row.PasswordHash
	}
	ok, stale, err := s.verify(ctx, password, encoded)
	if err != nil {
		return Session{}, err
	}
	if !known || !ok {
		return Session{}, ErrUnauthorized
	}
	if stale {
		if fresh, err := s.hash(ctx, password); err == nil {
			_ = s.op(ctx, func(ctx context.Context) error {
				return s.q.UpdatePasswordHash(ctx, accessdb.UpdatePasswordHashParams{UserID: row.UserID, PasswordHash: fresh})
			})
		}
	}
	token, h := NewSecret(SessionPrefix)
	var sess accessdb.InsertSessionRow
	err = s.op(ctx, func(ctx context.Context) error {
		var err error
		sess, err = s.q.InsertSession(ctx, accessdb.InsertSessionParams{
			TokenHash: h, UserID: row.UserID, TtlSeconds: int64(s.cfg.SessionTTL / time.Second),
		})
		return err
	})
	if err != nil {
		return Session{}, err
	}
	return Session{Token: token, ExpiresAt: sess.ExpiresAt.Time}, nil
}

// Logout revokes the caller's session.
func (s *Service) Logout(ctx context.Context, p Principal) error {
	if p.Kind != KindSession {
		return ErrForbidden
	}
	return s.op(ctx, func(ctx context.Context) error { return s.q.RevokeSession(ctx, p.Credential) })
}

// Invitation is a freshly issued invitation; Token is shown once.
type Invitation struct {
	ID        pgtype.UUID
	Token     string
	ExpiresAt time.Time
}

// CreateInvitation issues an invitation. actor is invalid (zero) for the
// bootstrap command.
func (s *Service) CreateInvitation(ctx context.Context, actor pgtype.UUID, role string, grants []string, ttl time.Duration) (Invitation, error) {
	if (role != RoleAdmin && role != RoleMember) || ttl <= 0 || ttl > MaxInvitationTTL || !validGrants(grants) {
		return Invitation{}, ErrInvalid
	}
	grants = normalize(grants)
	token, h := NewSecret(InvitationPrefix)
	var inv Invitation
	err := s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		row, err := q.InsertInvitation(ctx, accessdb.InsertInvitationParams{
			TokenHash: h, Role: role, Grants: grants, CreatedBy: actor, TtlSeconds: int64(ttl / time.Second),
		})
		if err != nil {
			return err
		}
		inv = Invitation{ID: row.InvitationID, Token: token, ExpiresAt: row.ExpiresAt.Time}
		return audit(ctx, q, actor, "invitation.create", row.InvitationID.String(),
			map[string]any{"role": role, "grants": grants, "expires_at": inv.ExpiresAt})
	})
	return inv, err
}

// InvitationInfo is an invitation as admins see it: never the token or
// its hash.
type InvitationInfo struct {
	ID        string    `json:"invitation_id"`
	Role      string    `json:"role"`
	Grants    []string  `json:"grants"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// Status is active, consumed, revoked or expired.
	Status string `json:"status"`
}

// ListInvitations lists every retained invitation, newest first.
func (s *Service) ListInvitations(ctx context.Context) ([]InvitationInfo, error) {
	var rows []accessdb.ListInvitationsRow
	err := s.op(ctx, func(ctx context.Context) error {
		var err error
		rows, err = s.q.ListInvitations(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]InvitationInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, InvitationInfo{
			ID: r.InvitationID.String(), Role: r.Role, Grants: r.Grants,
			CreatedAt: r.CreatedAt.Time, ExpiresAt: r.ExpiresAt.Time, Status: r.Status,
		})
	}
	return out, nil
}

// RevokeInvitation withdraws an unused invitation.
func (s *Service) RevokeInvitation(ctx context.Context, actor, id pgtype.UUID) error {
	return s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		if _, err := q.RevokeInvitation(ctx, id); err != nil {
			return notFoundAs(err, ErrNotFound)
		}
		return audit(ctx, q, actor, "invitation.revoke", id.String(), nil)
	})
}

// Key describes an API key; Secret is set only when it is issued.
type Key struct {
	ID         pgtype.UUID `json:"-"`
	Name       string      `json:"name"`
	Scopes     []string    `json:"scopes"`
	CreatedAt  time.Time   `json:"created_at"`
	RevokedAt  *time.Time  `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time  `json:"last_used_at,omitempty"`
	Secret     string      `json:"secret,omitempty"`
}

// CreateKey issues a key for the caller, who must hold the api grant.
func (s *Service) CreateKey(ctx context.Context, p Principal, name string, scopes []string) (Key, error) {
	if !p.HasGrant(GrantAPI) {
		return Key{}, ErrForbidden
	}
	if len(name) == 0 || len(name) > 64 || len(scopes) == 0 || !validScopes(scopes) {
		return Key{}, ErrInvalid
	}
	scopes = normalize(scopes)
	var key Key
	err := s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		if err := lockKeyIssuer(ctx, q, p.UserID); err != nil {
			return err
		}
		n, err := q.CountActiveKeys(ctx, p.UserID)
		if err != nil {
			return err
		}
		if n >= int64(s.cfg.MaxKeys) {
			return ErrLimit
		}
		key, err = insertKey(ctx, q, p.UserID, name, scopes)
		if err != nil {
			return err
		}
		return audit(ctx, q, p.UserID, "key.create", key.ID.String(), map[string]any{"name": name, "scopes": scopes})
	})
	return key, err
}

// RotateKey revokes one of the caller's keys and issues its replacement
// with the same name and scopes.
func (s *Service) RotateKey(ctx context.Context, p Principal, id pgtype.UUID) (Key, error) {
	if !p.HasGrant(GrantAPI) {
		return Key{}, ErrForbidden
	}
	var key Key
	err := s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		if err := lockKeyIssuer(ctx, q, p.UserID); err != nil {
			return err
		}
		old, err := q.RevokeOwnKey(ctx, accessdb.RevokeOwnKeyParams{KeyID: id, UserID: p.UserID})
		if err != nil {
			return notFoundAs(err, ErrNotFound)
		}
		key, err = insertKey(ctx, q, p.UserID, old.Name, old.Scopes)
		if err != nil {
			return err
		}
		return audit(ctx, q, p.UserID, "key.rotate", id.String(), map[string]any{"replacement": key.ID.String()})
	})
	return key, err
}

// lockKeyIssuer locks the user row and re-checks the api grant inside the
// transaction. SetGrant takes the same lock, so a key is never issued
// concurrently with the grant's removal and left behind unrevoked; the
// Principal's grants alone could be stale.
func lockKeyIssuer(ctx context.Context, q *accessdb.Queries, user pgtype.UUID) error {
	if _, err := q.LockUser(ctx, user); err != nil {
		return notFoundAs(err, ErrUnauthorized)
	}
	ok, err := q.HoldsGrant(ctx, accessdb.HoldsGrantParams{UserID: user, Scope: GrantAPI})
	if err != nil {
		return err
	}
	if !ok {
		return ErrForbidden
	}
	return nil
}

func insertKey(ctx context.Context, q *accessdb.Queries, user pgtype.UUID, name string, scopes []string) (Key, error) {
	secret, h := NewSecret(KeyPrefix)
	row, err := q.InsertKey(ctx, accessdb.InsertKeyParams{UserID: user, Name: name, SecretHash: h, Scopes: scopes})
	if err != nil {
		return Key{}, err
	}
	return Key{ID: row.KeyID, Name: name, Scopes: scopes, CreatedAt: row.CreatedAt.Time, Secret: secret}, nil
}

// ListKeys lists a user's keys without secrets.
func (s *Service) ListKeys(ctx context.Context, user pgtype.UUID) ([]Key, error) {
	var rows []accessdb.ListKeysRow
	err := s.op(ctx, func(ctx context.Context) error {
		var err error
		rows, err = s.q.ListKeys(ctx, user)
		return err
	})
	if err != nil {
		return nil, err
	}
	keys := make([]Key, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, Key{
			ID: r.KeyID, Name: r.Name, Scopes: r.Scopes, CreatedAt: r.CreatedAt.Time,
			RevokedAt: timePtr(r.RevokedAt), LastUsedAt: timePtr(r.LastUsedAt),
		})
	}
	return keys, nil
}

// RevokeKey revokes one of the caller's own keys; another user's key is
// not found.
func (s *Service) RevokeKey(ctx context.Context, p Principal, id pgtype.UUID) error {
	return s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		if _, err := q.RevokeOwnKey(ctx, accessdb.RevokeOwnKeyParams{KeyID: id, UserID: p.UserID}); err != nil {
			return notFoundAs(err, ErrNotFound)
		}
		return audit(ctx, q, p.UserID, "key.revoke", id.String(), nil)
	})
}

// AdminRevokeKey revokes any user's key.
func (s *Service) AdminRevokeKey(ctx context.Context, actor, id pgtype.UUID) error {
	return s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		row, err := q.RevokeAnyKey(ctx, id)
		if err != nil {
			return notFoundAs(err, ErrNotFound)
		}
		return audit(ctx, q, actor, "key.revoke", id.String(), map[string]any{"owner": row.UserID.String()})
	})
}

// Settings returns the saved view; ok is false when the user keeps the
// defaults.
func (s *Service) Settings(ctx context.Context, user pgtype.UUID) (preset, size string, ok bool, err error) {
	var row accessdb.GetSettingsRow
	err = s.op(ctx, func(ctx context.Context) error {
		var err error
		row, err = s.q.GetSettings(ctx, user)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return row.PresetVersion, row.RequestedQuote, true, nil
}

// PutSettings saves the caller's view; the caller validates it first.
func (s *Service) PutSettings(ctx context.Context, p Principal, preset, size string) error {
	return s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		if err := q.PutSettings(ctx, accessdb.PutSettingsParams{UserID: p.UserID, PresetVersion: preset, RequestedQuote: size}); err != nil {
			return err
		}
		return audit(ctx, q, p.UserID, "settings.update", p.UserID.String(),
			map[string]any{"preset_version": preset, "requested_quote": size})
	})
}

// User is an account as admins see it.
type User struct {
	ID         string     `json:"user_id"`
	Username   string     `json:"username"`
	Role       string     `json:"role"`
	Grants     []string   `json:"grants"`
	CreatedAt  time.Time  `json:"created_at"`
	DisabledAt *time.Time `json:"disabled_at,omitempty"`
}

// ListUsers lists every account.
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	var rows []accessdb.ListUsersRow
	err := s.op(ctx, func(ctx context.Context) error {
		var err error
		rows, err = s.q.ListUsers(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	users := make([]User, 0, len(rows))
	for _, r := range rows {
		users = append(users, User{
			ID: r.UserID.String(), Username: r.Username, Role: r.Role, Grants: r.Grants,
			CreatedAt: r.CreatedAt.Time, DisabledAt: timePtr(r.DisabledAt),
		})
	}
	return users, nil
}

// SetGrant adds or removes one grant; a no-op change writes no audit row.
// Removing the api grant also revokes every key of the user, so granting
// it again cannot revive a forgotten or leaked key.
func (s *Service) SetGrant(ctx context.Context, actor, user pgtype.UUID, scope string, on bool) error {
	if !validGrants([]string{scope}) {
		return ErrInvalid
	}
	return s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		// The user lock orders this change against key issuance.
		if _, err := q.LockUser(ctx, user); err != nil {
			return notFoundAs(err, ErrNotFound)
		}
		if on {
			n, err := q.InsertGrant(ctx, accessdb.InsertGrantParams{UserID: user, Scope: scope, GrantedBy: actor})
			if err != nil || n == 0 {
				return err
			}
			return audit(ctx, q, actor, "grant.add", user.String(), map[string]any{"scope": scope})
		}
		n, err := q.DeleteGrant(ctx, accessdb.DeleteGrantParams{UserID: user, Scope: scope})
		if err != nil || n == 0 {
			return err
		}
		detail := map[string]any{"scope": scope}
		if scope == GrantAPI {
			revoked, err := q.RevokeUserKeys(ctx, user)
			if err != nil {
				return err
			}
			detail["keys_revoked"] = revoked
		}
		return audit(ctx, q, actor, "grant.remove", user.String(), detail)
	})
}

// DisableUser disables an account; its sessions and keys stop working at
// once. The last active admin cannot be disabled.
func (s *Service) DisableUser(ctx context.Context, actor, user pgtype.UUID) error {
	return s.tx(ctx, func(ctx context.Context, q *accessdb.Queries) error {
		admins, err := q.LockActiveAdmins(ctx)
		if err != nil {
			return err
		}
		if len(admins) == 1 && admins[0] == user {
			return ErrLastAdmin
		}
		n, err := q.DisableUser(ctx, user)
		if err != nil {
			return err
		}
		if n == 0 {
			exists, err := q.UserExists(ctx, user)
			if err != nil {
				return err
			}
			if !exists {
				return ErrNotFound
			}
			return nil // already disabled
		}
		return audit(ctx, q, actor, "user.disable", user.String(), nil)
	})
}

// StillValid returns which of the given session and key credentials may
// keep an open stream.
func (s *Service) StillValid(ctx context.Context, sessions, keys []pgtype.UUID) (map[pgtype.UUID]bool, error) {
	return stillValid(ctx, s.q, s.cfg.QueryTimeout, sessions, keys)
}

func stillValid(ctx context.Context, q *accessdb.Queries, timeout time.Duration, sessions, keys []pgtype.UUID) (map[pgtype.UUID]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	valid := make(map[pgtype.UUID]bool, len(sessions)+len(keys))
	if len(sessions) > 0 {
		ids, err := q.ValidSessions(ctx, sessions)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			valid[id] = true
		}
	}
	if len(keys) > 0 {
		ids, err := q.ValidStreamKeys(ctx, keys)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			valid[id] = true
		}
	}
	return valid, nil
}

// Housekeep deletes sessions and invitations expired, and keys revoked,
// over a week ago. One failing purge does not stop the others.
func (s *Service) Housekeep(ctx context.Context) error {
	var errs []error
	for _, purge := range []func(context.Context) (int64, error){
		s.q.DeleteExpiredSessions, s.q.DeleteRevokedKeys, s.q.DeleteExpiredInvitations,
	} {
		errs = append(errs, s.op(ctx, func(ctx context.Context) error {
			_, err := purge(ctx)
			return err
		}))
	}
	return errors.Join(errs...)
}

// hash and verify bound concurrent Argon2 work, so a login burst cannot
// exhaust memory; a caller that waits too long gets ErrBusy.
func (s *Service) hash(ctx context.Context, password string) (string, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return HashPassword(password, s.cfg.Argon2), nil
}

func (s *Service) verify(ctx context.Context, password, encoded string) (ok, stale bool, err error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return false, false, err
	}
	defer release()
	ok, stale, err = VerifyPassword(password, encoded, s.cfg.Argon2)
	if err != nil {
		return false, false, fmt.Errorf("access: stored password hash: %w", err)
	}
	return ok, stale, nil
}

func (s *Service) acquire(ctx context.Context) (func(), error) {
	timer := time.NewTimer(s.cfg.HashWait)
	defer timer.Stop()
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, nil
	case <-timer.C:
		return nil, ErrBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// op runs database work under the operation timeout.
func (s *Service) op(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.OpTimeout)
	defer cancel()
	return fn(ctx)
}

// tx runs fn in one transaction under the operation timeout; fn must use
// the context it is given.
func (s *Service) tx(ctx context.Context, fn func(context.Context, *accessdb.Queries) error) error {
	return s.op(ctx, func(ctx context.Context) error {
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return fn(ctx, s.q.WithTx(tx)) })
	})
}

func audit(ctx context.Context, q *accessdb.Queries, actor pgtype.UUID, action, target string, detail map[string]any) error {
	b := []byte("{}")
	if detail != nil {
		var err error
		if b, err = json.Marshal(detail); err != nil {
			return err
		}
	}
	return q.InsertAudit(ctx, accessdb.InsertAuditParams{ActorUserID: actor, Action: action, Target: target, Detail: b})
}

func notFoundAs(err, as error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return as
	}
	return err
}

func validGrants(gs []string) bool {
	for _, g := range gs {
		if g != GrantAPI && g != GrantBot && g != GrantChannel {
			return false
		}
	}
	return true
}

func validScopes(ss []string) bool {
	for _, s := range ss {
		if !validScope(s) {
			return false
		}
	}
	return true
}

func validScope(s string) bool { return s == ScopeRead || s == ScopeSettings }

func normalize(ss []string) []string {
	out := append([]string{}, ss...) // never nil: the columns are NOT NULL
	slices.Sort(out)
	return slices.Compact(out)
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}
