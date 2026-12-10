// Package store holds Heraldo's single SQLite database. The WhatsApp session
// (whatsmeow_* tables) and Heraldo's own state (heraldo_* tables) live in the
// same file, so one backup covers everything.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite"
)

// Dialect is the name whatsmeow's sqlstore needs for this driver.
const Dialect = "sqlite"

// Occurrence statuses.
const (
	StatusPending   = "pending"   // waiting for its time
	StatusSent      = "sent"      // delivered to WhatsApp
	StatusFailed    = "failed"    // gave up after too many attempts
	StatusCancelled = "cancelled" // removed or rescheduled in Google before it fired
	StatusMissed    = "missed"    // its day ended before it could be sent
	StatusReported  = "reported"  // listed in a morning summary
)

type Store struct {
	DB *sql.DB
}

// Open opens (or creates) the database at path and applies Heraldo's schema.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	s := &Store{DB: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate(ctx context.Context) error {
	const schema = `
CREATE TABLE IF NOT EXISTS heraldo_kv (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS heraldo_occurrences (
	key         TEXT PRIMARY KEY,
	source      TEXT NOT NULL,
	source_id   TEXT NOT NULL,
	list_id     TEXT NOT NULL DEFAULT '',
	title       TEXT NOT NULL,
	notes       TEXT NOT NULL DEFAULT '',
	local_date  TEXT NOT NULL,
	local_time  TEXT NOT NULL,
	all_day     INTEGER NOT NULL DEFAULT 0,
	status      TEXT NOT NULL,
	attempts    INTEGER NOT NULL DEFAULT 0,
	last_error  TEXT NOT NULL DEFAULT '',
	sent_at     INTEGER NOT NULL DEFAULT 0,
	google_done INTEGER NOT NULL DEFAULT 0,
	next_try_at INTEGER NOT NULL DEFAULT 0,
	updated_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS heraldo_occ_date ON heraldo_occurrences(local_date, status);
`
	if _, err := s.DB.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}
	if err := s.ensureColumn(ctx, "heraldo_occurrences", "next_try_at", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	return s.ensureColumn(ctx, "heraldo_occurrences", "sent_late", "INTEGER NOT NULL DEFAULT 0")
}

// ensureColumn adds a column to databases created by an earlier version.
func (s *Store) ensureColumn(ctx context.Context, table, column, def string) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, def))
	return err
}

// ---- key/value ----

// Get returns the value for key, or "" and false when it is not set.
func (s *Store) Get(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.DB.QueryRowContext(ctx, `SELECT value FROM heraldo_kv WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

func (s *Store) Set(ctx context.Context, key, value string) error {
	_, err := s.DB.ExecContext(ctx, `
INSERT INTO heraldo_kv(key, value, updated_at) VALUES(?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, time.Now().Unix())
	return err
}

func (s *Store) Delete(ctx context.Context, key string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM heraldo_kv WHERE key = ?`, key)
	return err
}

// ---- occurrences ----

// Occurrence is one reminder on one day at one time.
type Occurrence struct {
	Key        string
	Source     string
	SourceID   string
	ListID     string
	Title      string
	Notes      string
	LocalDate  string // 2006-01-02
	LocalTime  string // 15:04
	AllDay     bool
	Status     string
	Attempts   int
	LastError  string
	SentAt     time.Time
	GoogleDone bool
	NextTry    time.Time // zero means "as soon as it is due"
	SentLate   bool      // went out PAST DUE, so it is left open in Google
}

const occCols = `key, source, source_id, list_id, title, notes, local_date, local_time, all_day,
	status, attempts, last_error, sent_at, google_done, next_try_at, sent_late`

func scanOcc(row interface{ Scan(...any) error }) (Occurrence, error) {
	var o Occurrence
	var allDay, googleDone, sentLate int
	var sentAt, nextTry int64
	err := row.Scan(&o.Key, &o.Source, &o.SourceID, &o.ListID, &o.Title, &o.Notes, &o.LocalDate,
		&o.LocalTime, &allDay, &o.Status, &o.Attempts, &o.LastError, &sentAt, &googleDone, &nextTry, &sentLate)
	if nextTry > 0 {
		o.NextTry = time.Unix(nextTry, 0)
	}
	o.AllDay = allDay == 1
	o.GoogleDone = googleDone == 1
	o.SentLate = sentLate == 1
	if sentAt > 0 {
		o.SentAt = time.Unix(sentAt, 0)
	}
	return o, err
}

func (s *Store) queryOccs(ctx context.Context, where string, args ...any) ([]Occurrence, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+occCols+` FROM heraldo_occurrences WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Occurrence
	for rows.Next() {
		o, err := scanOcc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// GetOccurrence returns one occurrence by key.
func (s *Store) GetOccurrence(ctx context.Context, key string) (Occurrence, bool, error) {
	list, err := s.queryOccs(ctx, `key = ?`, key)
	if err != nil || len(list) == 0 {
		return Occurrence{}, false, err
	}
	return list[0], true, nil
}

// UpsertPending adds an occurrence if it is new. If it already exists and is
// still pending, its title and notes are refreshed; anything already sent,
// failed or reported is left alone so it is never sent twice. A cancelled
// occurrence that reappears (for example, an event moved back) is revived.
func (s *Store) UpsertPending(ctx context.Context, o Occurrence) error {
	allDay := 0
	if o.AllDay {
		allDay = 1
	}
	_, err := s.DB.ExecContext(ctx, `
INSERT INTO heraldo_occurrences(key, source, source_id, list_id, title, notes, local_date, local_time, all_day, status, updated_at)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)
ON CONFLICT(key) DO UPDATE SET
	title = excluded.title,
	notes = excluded.notes,
	list_id = excluded.list_id,
	status = CASE WHEN heraldo_occurrences.status = 'cancelled' THEN 'pending' ELSE heraldo_occurrences.status END,
	updated_at = excluded.updated_at
WHERE heraldo_occurrences.status IN ('pending', 'cancelled')`,
		o.Key, o.Source, o.SourceID, o.ListID, o.Title, o.Notes, o.LocalDate, o.LocalTime, allDay, time.Now().Unix())
	return err
}

// CancelMissing marks pending occurrences of source on date as cancelled when
// their key is not in keep. Only call it after a successful fetch of source.
func (s *Store) CancelMissing(ctx context.Context, source, date string, keep map[string]bool) error {
	pending, err := s.queryOccs(ctx, `source = ? AND local_date = ? AND status = 'pending'`, source, date)
	if err != nil {
		return err
	}
	for _, o := range pending {
		if keep[o.Key] {
			continue
		}
		if err := s.SetStatus(ctx, o.Key, StatusCancelled, ""); err != nil {
			return err
		}
	}
	return nil
}

// ForDate lists all occurrences for a day, earliest first.
func (s *Store) ForDate(ctx context.Context, date string) ([]Occurrence, error) {
	return s.queryOccs(ctx, `local_date = ? ORDER BY local_time, title`, date)
}

// PendingForDate lists pending occurrences for a day, earliest first.
func (s *Store) PendingForDate(ctx context.Context, date string) ([]Occurrence, error) {
	return s.queryOccs(ctx, `local_date = ? AND status = 'pending' ORDER BY local_time, title`, date)
}

// RollOver marks pending or failed occurrences from days before today as missed.
func (s *Store) RollOver(ctx context.Context, today string) error {
	_, err := s.DB.ExecContext(ctx, `
UPDATE heraldo_occurrences SET status = 'missed', updated_at = ?
WHERE local_date < ? AND status IN ('pending', 'failed')`, time.Now().Unix(), today)
	return err
}

// Missed lists occurrences that ended up missed and were not yet reported.
func (s *Store) Missed(ctx context.Context) ([]Occurrence, error) {
	return s.queryOccs(ctx, `status = 'missed' ORDER BY local_date, local_time`)
}

// UnfinishedGoogleTasks lists Google Tasks sent on time but not yet marked
// completed in Google. Tasks sent late are left for the user to complete.
func (s *Store) UnfinishedGoogleTasks(ctx context.Context) ([]Occurrence, error) {
	return s.queryOccs(ctx, `source = 'task' AND status = 'sent' AND sent_late = 0 AND google_done = 0`)
}

func (s *Store) SetStatus(ctx context.Context, key, status, lastError string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE heraldo_occurrences SET status = ?, last_error = ?, updated_at = ? WHERE key = ?`,
		status, lastError, time.Now().Unix(), key)
	return err
}

// MarkSent records a delivery and whether it went out late. It is a single
// statement, so a crash cannot leave the record half-written.
func (s *Store) MarkSent(ctx context.Context, key string, at time.Time, late bool) error {
	lateInt := 0
	if late {
		lateInt = 1
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE heraldo_occurrences SET status = 'sent', last_error = '', sent_at = ?, sent_late = ?, updated_at = ? WHERE key = ?`,
		at.Unix(), lateInt, time.Now().Unix(), key)
	return err
}

// RecordFailure counts a failed attempt and returns the new attempt count.
func (s *Store) RecordFailure(ctx context.Context, key, lastError string) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `
UPDATE heraldo_occurrences SET attempts = attempts + 1, last_error = ?, updated_at = ?
WHERE key = ? RETURNING attempts`, lastError, time.Now().Unix(), key).Scan(&n)
	return n, err
}

// RetryAt schedules the next attempt for a pending occurrence.
func (s *Store) RetryAt(ctx context.Context, key string, at time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE heraldo_occurrences SET next_try_at = ?, updated_at = ? WHERE key = ?`,
		at.Unix(), time.Now().Unix(), key)
	return err
}

func (s *Store) MarkGoogleDone(ctx context.Context, key string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE heraldo_occurrences SET google_done = 1, updated_at = ? WHERE key = ?`, time.Now().Unix(), key)
	return err
}

// Prune deletes occurrences older than the given date, keeping the database small.
func (s *Store) Prune(ctx context.Context, before string) error {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM heraldo_occurrences WHERE local_date < ? AND status NOT IN ('missed', 'pending')`, before); err != nil {
		return err
	}
	// Daily "already sent" markers such as summary:2026-12-04.
	_, err := s.DB.ExecContext(ctx, `
DELETE FROM heraldo_kv
WHERE (key LIKE 'summary:%' OR key LIKE 'heartbeat:%') AND substr(key, instr(key, ':') + 1) < ?`, before)
	return err
}
