package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/pliu/codey/internal/session"
)

// SQLite stores each session as a JSON document in a sessions table. The
// document column keeps the schema stable while the Session struct evolves;
// id and created_at are extracted for keying and ordering.
type SQLite struct {
	db *sql.DB
}

var _ Store = (*SQLite)(nil)

func NewSQLite(path string) (*SQLite, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// SQLite allows one writer; a single connection serializes all access and
	// makes read-modify-write transactions safe across goroutines.
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`PRAGMA journal_mode = WAL`,
		`CREATE TABLE IF NOT EXISTS sessions (
			id         TEXT PRIMARY KEY,
			data       TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS meta (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("init sqlite schema: %w", err)
		}
	}
	st := &SQLite{db: db}
	if err := st.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return st, nil
}

// schemaVersion marks the latest one-time migration pass over existing rows.
// migrate skips the (full-table) backfill when the stored version is current,
// so a restart doesn't rescan and rewrite every session. Bump it when a new
// backfill needs to run.
const (
	schemaVersionKey = "schema_version"
	schemaVersion    = "1"
)

func (st *SQLite) migrate() error {
	for _, c := range []struct {
		name string
		typ  string
	}{
		{"provider", "TEXT"},
		{"owner", "TEXT"},
		{"repo", "TEXT"},
		{"issue_number", "INTEGER"},
		{"review_trigger_comment_id", "INTEGER"},
	} {
		ok, err := st.hasColumn("sessions", c.name)
		if err != nil {
			return err
		}
		if !ok {
			if _, err := st.db.Exec(`ALTER TABLE sessions ADD COLUMN ` + c.name + ` ` + c.typ); err != nil {
				return fmt.Errorf("add sessions.%s: %w", c.name, err)
			}
		}
	}
	ver, _, err := st.GetMeta(schemaVersionKey)
	if err != nil {
		return err
	}
	if ver != schemaVersion {
		if err := st.backfillSessionColumns(); err != nil {
			return err
		}
	}
	if _, err := st.db.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS sessions_issue_unique
		ON sessions(provider, owner, repo, issue_number)
		WHERE issue_number IS NOT NULL`); err != nil {
		return fmt.Errorf("create issue index: %w", err)
	}
	if _, err := st.db.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS sessions_review_trigger_unique
		ON sessions(provider, owner, repo, review_trigger_comment_id)
		WHERE review_trigger_comment_id IS NOT NULL`); err != nil {
		return fmt.Errorf("create review trigger index: %w", err)
	}
	// Review-trigger discovery no longer keeps a cursor; drop the row it left
	// behind in databases created by older versions.
	if _, err := st.db.Exec(`DELETE FROM meta WHERE key = 'pr_review_trigger_cursor'`); err != nil {
		return fmt.Errorf("remove stale review trigger cursor: %w", err)
	}
	// Record the version only after the whole pass (backfill + indexes)
	// succeeded, so an interrupted migration is retried on the next open.
	if ver != schemaVersion {
		if err := st.PutMeta(schemaVersionKey, schemaVersion); err != nil {
			return err
		}
	}
	return nil
}

func (st *SQLite) hasColumn(table, column string) (bool, error) {
	rows, err := st.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (st *SQLite) backfillSessionColumns() error {
	rows, err := st.db.Query(`SELECT id, data FROM sessions`)
	if err != nil {
		return fmt.Errorf("backfill sessions: %w", err)
	}
	defer rows.Close()
	type row struct {
		id string
		s  session.Session
	}
	var rowsToUpdate []row
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return err
		}
		var s session.Session
		if err := json.Unmarshal([]byte(data), &s); err != nil {
			return fmt.Errorf("decode session %s during backfill: %w", id, err)
		}
		rowsToUpdate = append(rowsToUpdate, row{id: id, s: s})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range rowsToUpdate {
		if _, err := st.db.Exec(`
			UPDATE sessions
			SET provider = ?, owner = ?, repo = ?, issue_number = ?, review_trigger_comment_id = ?
			WHERE id = ?`,
			nullString(r.s.Provider), nullString(r.s.Owner), nullString(r.s.Repo),
			nullIssueNumber(r.s), nullReviewTriggerID(r.s), r.id); err != nil {
			return fmt.Errorf("backfill session %s: %w", r.id, err)
		}
	}
	return nil
}

func (st *SQLite) List() ([]session.Session, error) {
	rows, err := st.db.Query(`SELECT data FROM sessions ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var out []session.Session
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var s session.Session
		if err := json.Unmarshal([]byte(data), &s); err != nil {
			return nil, fmt.Errorf("decode session: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (st *SQLite) Get(id string) (session.Session, bool, error) {
	var data string
	err := st.db.QueryRow(`SELECT data FROM sessions WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return session.Session{}, false, nil
	}
	if err != nil {
		return session.Session{}, false, fmt.Errorf("get session %s: %w", id, err)
	}
	var s session.Session
	if err := json.Unmarshal([]byte(data), &s); err != nil {
		return session.Session{}, false, fmt.Errorf("decode session %s: %w", id, err)
	}
	return s, true, nil
}

func (st *SQLite) GetByIssue(provider, owner, repo string, issueNumber int) (session.Session, bool, error) {
	var data string
	err := st.db.QueryRow(`
		SELECT data FROM sessions
		WHERE provider = ? AND owner = ? AND repo = ? AND issue_number = ?`,
		provider, owner, repo, issueNumber).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return session.Session{}, false, nil
	}
	if err != nil {
		return session.Session{}, false, fmt.Errorf("get session for issue %s:%s/%s#%d: %w", provider, owner, repo, issueNumber, err)
	}
	var s session.Session
	if err := json.Unmarshal([]byte(data), &s); err != nil {
		return session.Session{}, false, fmt.Errorf("decode session for issue %s:%s/%s#%d: %w", provider, owner, repo, issueNumber, err)
	}
	return s, true, nil
}

func (st *SQLite) Put(s session.Session) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// Plain INSERT (not upsert): creates must fail on id collision rather than
	// silently overwriting another session. Lifecycle changes use Update.
	_, err = st.db.Exec(`
		INSERT INTO sessions (id, data, created_at, provider, owner, repo, issue_number, review_trigger_comment_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ID, string(data), s.CreatedAt.UTC().Format(time.RFC3339Nano),
		nullString(s.Provider), nullString(s.Owner), nullString(s.Repo), nullIssueNumber(s), nullReviewTriggerID(s))
	if err != nil {
		return fmt.Errorf("put session %s: %w", s.ID, err)
	}
	return nil
}

func (st *SQLite) Update(id string, fn func(*session.Session)) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var data string
	err = tx.QueryRow(`SELECT data FROM sessions WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("session %s not found", id)
	}
	if err != nil {
		return fmt.Errorf("get session %s: %w", id, err)
	}
	var s session.Session
	if err := json.Unmarshal([]byte(data), &s); err != nil {
		return fmt.Errorf("decode session %s: %w", id, err)
	}

	fn(&s)
	s.UpdatedAt = time.Now().UTC()

	updated, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE sessions
		SET data = ?, provider = ?, owner = ?, repo = ?, issue_number = ?, review_trigger_comment_id = ?
		WHERE id = ?`,
		string(updated), nullString(s.Provider), nullString(s.Owner), nullString(s.Repo),
		nullIssueNumber(s), nullReviewTriggerID(s), id); err != nil {
		return fmt.Errorf("update session %s: %w", id, err)
	}
	return tx.Commit()
}

func (st *SQLite) GetMeta(key string) (string, bool, error) {
	var value string
	err := st.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get meta %s: %w", key, err)
	}
	return value, true, nil
}

func (st *SQLite) PutMeta(key, value string) error {
	_, err := st.db.Exec(`
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("put meta %s: %w", key, err)
	}
	return nil
}

func nullString(v string) sql.NullString {
	return sql.NullString{String: v, Valid: v != ""}
}

func nullIssueNumber(s session.Session) sql.NullInt64 {
	return sql.NullInt64{Int64: int64(s.IssueNumber), Valid: s.IssueNumber != 0}
}

func nullReviewTriggerID(s session.Session) sql.NullInt64 {
	return sql.NullInt64{Int64: s.ReviewTriggerCommentID, Valid: s.ReviewTriggerCommentID != 0}
}

func (st *SQLite) Close() error {
	return st.db.Close()
}
