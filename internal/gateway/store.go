package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, no cgo
)

// Store keeps API keys and per-day usage in SQLite. Only a SHA-256 of each
// key is stored; the plain key is shown once, when it is created.
type Store struct {
	db  *sql.DB
	Now func() time.Time
}

// Key is an API key's metadata.
type Key struct {
	ID            int64
	Name          string
	DailyTokens   int64 // 0 = unlimited
	DailyRequests int64 // 0 = unlimited
	Disabled      bool
	Created       string
}

// Usage is one key's consumption for one UTC day.
type Usage struct {
	Day      string
	Tokens   int64
	Requests int64
}

// ErrBadKey means the key is unknown or disabled.
var ErrBadKey = errors.New("invalid api key")

const schema = `
create table if not exists keys(
  id integer primary key,
  name text unique not null,
  hash text unique not null,
  daily_tokens integer not null default 0,
  daily_requests integer not null default 0,
  disabled integer not null default 0,
  created text not null
);
create table if not exists usage(
  key_id integer not null references keys(id),
  day text not null,
  tokens integer not null default 0,
  requests integer not null default 0,
  primary key(key_id, day)
);`

// OpenStore opens (and creates) the database. ":memory:" works for tests.
func OpenStore(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; also keeps ":memory:" a single database
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, Now: time.Now}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func hashKey(k string) string {
	h := sha256.Sum256([]byte(k))
	return hex.EncodeToString(h[:])
}

func (s *Store) day() string { return s.Now().UTC().Format("2006-01-02") }

// CreateKey makes a key and returns its plain value.
func (s *Store) CreateKey(name string, dailyTokens, dailyRequests int64) (string, error) {
	if name == "" {
		return "", errors.New("key name is required")
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	plain := "lgw_" + hex.EncodeToString(b)
	_, err := s.db.Exec(`insert into keys(name, hash, daily_tokens, daily_requests, created) values(?,?,?,?,?)`,
		name, hashKey(plain), dailyTokens, dailyRequests, s.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return "", fmt.Errorf("create key %q: %w", name, err)
	}
	return plain, nil
}

// SetBudget changes a key's daily limits.
func (s *Store) SetBudget(name string, dailyTokens, dailyRequests int64) error {
	return s.one(`update keys set daily_tokens=?, daily_requests=? where name=?`, dailyTokens, dailyRequests, name)
}

// DisableKey revokes a key without deleting its usage history.
func (s *Store) DisableKey(name string) error {
	return s.one(`update keys set disabled=1 where name=?`, name)
}

func (s *Store) one(q string, args ...any) error {
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no key named %q", args[len(args)-1])
	}
	return nil
}

// Authenticate looks a plain key up.
func (s *Store) Authenticate(plain string) (Key, error) {
	var k Key
	var disabled int
	err := s.db.QueryRow(`select id, name, daily_tokens, daily_requests, disabled, created from keys where hash=?`, hashKey(plain)).
		Scan(&k.ID, &k.Name, &k.DailyTokens, &k.DailyRequests, &disabled, &k.Created)
	if errors.Is(err, sql.ErrNoRows) || disabled != 0 {
		return Key{}, ErrBadKey
	}
	k.Disabled = disabled != 0
	return k, err
}

// Keys lists every key.
func (s *Store) Keys() ([]Key, error) {
	rows, err := s.db.Query(`select id, name, daily_tokens, daily_requests, disabled, created from keys order by name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Key
	for rows.Next() {
		var k Key
		var disabled int
		if err := rows.Scan(&k.ID, &k.Name, &k.DailyTokens, &k.DailyRequests, &disabled, &k.Created); err != nil {
			return nil, err
		}
		k.Disabled = disabled != 0
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) usage(keyID int64) (Usage, error) {
	u := Usage{Day: s.day()}
	err := s.db.QueryRow(`select tokens, requests from usage where key_id=? and day=?`, keyID, u.Day).Scan(&u.Tokens, &u.Requests)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return u, err
}

// UsageToday reports a key's usage for the current UTC day.
func (s *Store) UsageToday(name string) (Usage, error) {
	var id int64
	if err := s.db.QueryRow(`select id from keys where name=?`, name).Scan(&id); err != nil {
		return Usage{}, err
	}
	return s.usage(id)
}

// BudgetError says which daily budget is spent and when it resets.
type BudgetError struct {
	Kind       string // "token" or "request"
	RetryAfter time.Duration
}

func (e *BudgetError) Error() string {
	return fmt.Sprintf("daily %s budget spent; resets at 00:00 UTC", e.Kind)
}

// Admit checks the key's budgets and, if there is room, counts the request.
// Token budgets are checked at admission, so one request can overshoot.
func (s *Store) Admit(k Key) error {
	u, err := s.usage(k.ID)
	if err != nil {
		return err
	}
	now := s.Now().UTC()
	reset := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC).Sub(now)
	if k.DailyTokens > 0 && u.Tokens >= k.DailyTokens {
		return &BudgetError{Kind: "token", RetryAfter: reset}
	}
	if k.DailyRequests > 0 && u.Requests >= k.DailyRequests {
		return &BudgetError{Kind: "request", RetryAfter: reset}
	}
	return s.Add(k.ID, 0, 1)
}

// Add records tokens and requests against today's usage.
func (s *Store) Add(keyID, tokens, requests int64) error {
	_, err := s.db.Exec(`insert into usage(key_id, day, tokens, requests) values(?,?,?,?)
      on conflict(key_id, day) do update set tokens=tokens+excluded.tokens, requests=requests+excluded.requests`,
		keyID, s.day(), tokens, requests)
	return err
}
