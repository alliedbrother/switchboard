// Package store keeps every synced message in SQLite and searches it with FTS5.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

// messages.live is 0 while a folder is being rebuilt after the server changed
// its UID validity; the old rows stay readable until the replacement is complete.
const schema = `
CREATE TABLE IF NOT EXISTS accounts (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL DEFAULT 'imap',
  addr TEXT NOT NULL,
  security TEXT NOT NULL,
  user TEXT NOT NULL,
  folders TEXT NOT NULL,
  secret_name TEXT NOT NULL,
  last_sync_at INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT ''
);
-- Extra copies of a message that another folder already holds: one indexed row, several memberships.
CREATE TABLE IF NOT EXISTS folder_refs (
  account TEXT NOT NULL, message_id TEXT NOT NULL, folder TEXT NOT NULL, uidvalidity INTEGER NOT NULL, uid INTEGER NOT NULL,
  live INTEGER NOT NULL DEFAULT 1,
  PRIMARY KEY (account, folder, uidvalidity, uid)
);
CREATE TABLE IF NOT EXISTS seed_removed (id TEXT PRIMARY KEY);
-- Accounts the app re-added after verifying their login: a later config seed leaves them as verified.
CREATE TABLE IF NOT EXISTS user_accounts (id TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS owned_secrets (name TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS pending_cleanup (name TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY,
  account TEXT NOT NULL,
  folder TEXT NOT NULL,
  uidvalidity INTEGER NOT NULL,
  uid INTEGER NOT NULL,
  live INTEGER NOT NULL DEFAULT 1,
  message_id TEXT NOT NULL,
  thread_key TEXT NOT NULL,
  conv_id TEXT NOT NULL,
  subject TEXT NOT NULL,
  from_name TEXT NOT NULL,
  from_addr TEXT NOT NULL,
  sent_at INTEGER NOT NULL,
  body TEXT NOT NULL,
  UNIQUE(account, folder, uidvalidity, uid)
);
-- A message is indexed once per account while visible; a staged copy is unique only within the folder being
-- rebuilt, so one folder's abandoned rebuild cannot block another folder from staging the same message.
CREATE UNIQUE INDEX IF NOT EXISTS messages_identity_v2 ON messages(account, message_id, live, (CASE WHEN live=0 THEN folder ELSE '' END)) WHERE message_id != '';
CREATE INDEX IF NOT EXISTS messages_thread ON messages(account, thread_key);
CREATE INDEX IF NOT EXISTS messages_conv ON messages(conv_id);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  subject, sender, body, tokenize='unicode61 remove_diacritics 2');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages WHEN new.live=1 BEGIN
  INSERT INTO messages_fts(rowid, subject, sender, body) VALUES (new.id, new.subject, new.from_name || ' ' || new.from_addr, new.body);
END;
CREATE TRIGGER IF NOT EXISTS messages_publish AFTER UPDATE OF live ON messages WHEN old.live=0 AND new.live=1 BEGIN
  INSERT INTO messages_fts(rowid, subject, sender, body) VALUES (new.id, new.subject, new.from_name || ' ' || new.from_addr, new.body);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  DELETE FROM messages_fts WHERE rowid = old.id;
END;
CREATE TABLE IF NOT EXISTS sync_state (
  account TEXT NOT NULL, folder TEXT NOT NULL, uidvalidity INTEGER NOT NULL, last_uid INTEGER NOT NULL,
  PRIMARY KEY(account, folder));
CREATE TABLE IF NOT EXISTS devices (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS pairing_codes (
  code_hash TEXT PRIMARY KEY, expires_at INTEGER NOT NULL, used INTEGER NOT NULL DEFAULT 0);
`

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// One connection keeps SQLite from returning SQLITE_BUSY between sync and API writes.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	return &Store{db: db}, nil
}

// schemaVersion is bumped when a trigger or index changes shape. The old ones are dropped once, inside the same
// transaction that creates the new ones; every later open leaves the schema untouched, so another process
// never sees mail stored without its search row.
const schemaVersion = 2

func migrate(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// BEGIN IMMEDIATE takes the write lock up front, so busy_timeout applies while another process writes.
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	fail := func(err error) error { conn.ExecContext(ctx, "ROLLBACK"); return err }
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fail(err)
	}
	if version < schemaVersion {
		for _, q := range []string{"DROP TRIGGER IF EXISTS messages_ai", "DROP INDEX IF EXISTS messages_identity"} {
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return fail(err)
			}
		}
	}
	if _, err := conn.ExecContext(ctx, schema); err != nil {
		return fail(err)
	}
	if version < schemaVersion {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
			return fail(err)
		}
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

func (s *Store) Close() error { return s.db.Close() }

// ---- accounts ----

type Account struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Kind       string    `json:"kind"`
	Addr       string    `json:"addr"`
	Security   string    `json:"security"`
	User       string    `json:"user"`
	Folders    []string  `json:"folders"`
	SecretName string    `json:"-"`
	LastSyncAt time.Time `json:"last_sync_at"`
	LastError  string    `json:"last_error"`
}

// AccountID identifies a mailbox by server and login, never by its display
// name, so renaming or reusing a name cannot mix two mailboxes' mail.
func AccountID(addr, user string) string {
	h := sha256.Sum256([]byte(strings.ToLower(addr) + "\x00" + user))
	return hex.EncodeToString(h[:6])
}

var ErrAccountExists = errors.New("an account with this name or login already exists")

func (s *Store) AddAccount(a Account) error {
	f, _ := json.Marshal(a.Folders)
	_, err := s.db.Exec(`INSERT INTO accounts(id, name, kind, addr, security, user, folders, secret_name) VALUES (?,?,?,?,?,?,?,?)`,
		a.ID, a.Name, a.Kind, a.Addr, a.Security, a.User, string(f), a.SecretName)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrAccountExists
	}
	return err
}

// CommitReAdd records that an account was added from the app and its login verified: a removal mark for the
// same id is lifted, and later config seeding leaves the verified settings alone. The hub calls it only after
// the login succeeded, so a rejected re-add leaves the removal in force.
func (s *Store) CommitReAdd(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM seed_removed WHERE id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO user_accounts(id) VALUES (?)`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// UserAdded reports whether the app added the account itself.
func (s *Store) UserAdded(id string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM user_accounts WHERE id=?`, id).Scan(&n)
	return n > 0, err
}

// OwnSecret records that the hub created the vault entry `name`, and drops any cleanup still pending for the
// same name, so a replacement account's credential is never deleted by an earlier removal's retry.
func (s *Store) OwnSecret(name string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO owned_secrets(name) VALUES (?)`, name); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM pending_cleanup WHERE name=?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

// PendingCleanups lists hub-created credentials whose account is gone but whose deletion has not finished.
func (s *Store) PendingCleanups() ([]string, error) {
	// A credential a live account still names is never deleted, whichever removal queued it.
	if _, err := s.db.Exec(`DELETE FROM pending_cleanup WHERE 'vault:'||name IN (SELECT secret_name FROM accounts)`); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT name FROM pending_cleanup ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// SecretSharedWith reports whether an account other than id names the vault entry.
func (s *Store) SecretSharedWith(name, id string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM accounts WHERE secret_name=? AND id != ?`, "vault:"+name, id).Scan(&n)
	return n > 0, err
}

// CleanupDone forgets a pending cleanup once its credential is deleted.
func (s *Store) CleanupDone(name string) error {
	_, err := s.db.Exec(`DELETE FROM pending_cleanup WHERE name=?`, name)
	return err
}

// RemoveAccount deletes the account with its mail and cursors and, in the same transaction, records that a
// config-declared account stays removed (tombstone) and that its hub-created credential awaits deletion.
func (s *Store) RemoveAccount(id string, tombstone bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var secretName string
	if err := tx.QueryRow(`SELECT secret_name FROM accounts WHERE id=?`, id).Scan(&secretName); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, q := range []string{`DELETE FROM messages WHERE account=?`, `DELETE FROM folder_refs WHERE account=?`, `DELETE FROM sync_state WHERE account=?`, `DELETE FROM accounts WHERE id=?`, `DELETE FROM user_accounts WHERE id=?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if tombstone {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO seed_removed(id) VALUES (?)`, id); err != nil {
			return err
		}
	}
	if name, ok := strings.CutPrefix(secretName, "vault:"); ok {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM owned_secrets WHERE name=?`, name).Scan(&n); err != nil {
			return err
		}
		var shared int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM accounts WHERE secret_name=?`, "vault:"+name).Scan(&shared); err != nil {
			return err
		}
		if n > 0 && shared == 0 {
			if _, err := tx.Exec(`DELETE FROM owned_secrets WHERE name=?`, name); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO pending_cleanup(name) VALUES (?)`, name); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) SeedRemoved(id string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM seed_removed WHERE id=?`, id).Scan(&n)
	return n > 0, err
}

// UpsertAccount adds the account or updates its connection settings.
func (s *Store) UpsertAccount(a Account) error { return upsertAccount(s.db, a) }

func upsertAccount(x execer, a Account) error {
	f, _ := json.Marshal(a.Folders)
	_, err := x.Exec(`INSERT INTO accounts(id, name, kind, addr, security, user, folders, secret_name) VALUES (?,?,?,?,?,?,?,?)
	 ON CONFLICT(id) DO UPDATE SET name=excluded.name, security=excluded.security, folders=excluded.folders, secret_name=excluded.secret_name`,
		a.ID, a.Name, a.Kind, a.Addr, a.Security, a.User, string(f), a.SecretName)
	return err
}

func (s *Store) Accounts() ([]Account, error) { return accountsFrom(s.db) }

func accountsFrom(q queryer) ([]Account, error) {
	rows, err := q.Query(`SELECT id, name, kind, addr, security, user, folders, secret_name, last_sync_at, last_error FROM accounts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		var a Account
		var f string
		var at int64
		if err := rows.Scan(&a.ID, &a.Name, &a.Kind, &a.Addr, &a.Security, &a.User, &f, &a.SecretName, &at, &a.LastError); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(f), &a.Folders)
		if a.Folders == nil {
			a.Folders = []string{}
		}
		a.LastSyncAt = time.Unix(at, 0).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Account(id string) (Account, bool, error) {
	as, err := s.Accounts()
	if err != nil {
		return Account{}, false, err
	}
	for _, a := range as {
		if a.ID == id {
			return a, true, nil
		}
	}
	return Account{}, false, nil
}

// DeleteAccount removes an account with its mail and sync position.
func (s *Store) DeleteAccount(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM messages WHERE account=?`, `DELETE FROM folder_refs WHERE account=?`, `DELETE FROM sync_state WHERE account=?`, `DELETE FROM accounts WHERE id=?`, `DELETE FROM user_accounts WHERE id=?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetAccountStatus records the outcome of a sync: an empty errMsg means success.
func (s *Store) SetAccountStatus(id, errMsg string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE accounts SET last_error=?, last_sync_at=? WHERE id=?`, errMsg, at.Unix(), id)
	return err
}

// ---- messages ----

type Message struct {
	Account, Folder      string
	UIDValidity, UID     uint32
	MessageID, ThreadKey string
	Subject              string
	FromName, FromAddr   string
	SentAt               time.Time
	Body                 string
	Staged               bool // part of a folder rebuild that is not live yet
}

// AddMessage stores a message; it reports false when the message was already
// stored. A copy of a stored Message-ID from another folder is kept as a membership of the one indexed
// message, so resetting either folder later cannot lose mail the other still holds.
func (s *Store) AddMessage(m Message) (bool, error) { return addMessage(s.db, m) }

func addMessage(x execer, m Message) (bool, error) {
	live := liveFlag(m.Staged)
	// A sync still running when its account is removed must not put the mail back.
	res, err := x.Exec(`INSERT OR IGNORE INTO messages
	 (account, folder, uidvalidity, uid, live, message_id, thread_key, conv_id, subject, from_name, from_addr, sent_at, body)
	 SELECT ?,?,?,?,?,?,?,?,?,?,?,?,? WHERE EXISTS (SELECT 1 FROM accounts WHERE id=?)`,
		m.Account, m.Folder, m.UIDValidity, m.UID, live, m.MessageID, m.ThreadKey, convID(m.Account, m.ThreadKey),
		m.Subject, m.FromName, m.FromAddr, m.SentAt.Unix(), m.Body, m.Account)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	if m.MessageID == "" {
		return false, nil
	}
	_, err = x.Exec(`INSERT OR IGNORE INTO folder_refs(account, message_id, folder, uidvalidity, uid, live)
	 SELECT ?,?,?,?,?,? WHERE EXISTS (SELECT 1 FROM messages WHERE account=? AND message_id=? AND live=?
	   AND (live=1 OR folder=?) AND NOT (folder=? AND uidvalidity=? AND uid=?))`,
		m.Account, m.MessageID, m.Folder, m.UIDValidity, m.UID, live, m.Account, m.MessageID, live, m.Folder, m.Folder, m.UIDValidity, m.UID)
	return false, err
}

// ThreadKeyFor returns the thread of an already stored message-id, or "".
// A visible lookup sees only live mail. A rebuild of `folder` also sees that folder's own staged mail,
// preferring it, and never another folder's leftovers.
func (s *Store) ThreadKeyFor(account, messageID string, staged bool, folder string) (string, error) {
	var k string
	err := s.db.QueryRow(`SELECT thread_key FROM messages WHERE account=? AND message_id=? AND (live=1 OR (?=1 AND folder=?))
	 ORDER BY live ASC LIMIT 1`, account, messageID, liveFlag(!staged), folder).Scan(&k)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return k, err
}

// JoinThread moves every message filed under thread key `from` into `to`.
// A reply that arrives before its ancestors is filed under a provisional key;
// once the ancestor shows the real root, the provisional thread merges here.
// A rebuild of `folder` merges only that folder's staged mail, so an unfinished rebuild never changes
// threads people can see or another folder's leftovers.
func (s *Store) JoinThread(account, from, to string, staged bool, folder string) error {
	if from == to || from == "" {
		return nil
	}
	if staged {
		_, err := s.db.Exec(`UPDATE messages SET thread_key=?, conv_id=? WHERE account=? AND thread_key=? AND live=0 AND folder=?`,
			to, convID(account, to), account, from, folder)
		return err
	}
	_, err := s.db.Exec(`UPDATE messages SET thread_key=?, conv_id=? WHERE account=? AND thread_key=? AND live=1`,
		to, convID(account, to), account, from)
	return err
}

func liveFlag(staged bool) int {
	if staged {
		return 0
	}
	return 1
}

// SyncPosition returns the stored UID validity and highest UID for a folder.
func (s *Store) SyncPosition(account, folder string) (validity, lastUID uint32, err error) {
	err = s.db.QueryRow(`SELECT uidvalidity, last_uid FROM sync_state WHERE account=? AND folder=?`, account, folder).Scan(&validity, &lastUID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return
}

func (s *Store) SetSyncPosition(account, folder string, validity, lastUID uint32) error {
	return setPosition(s.db, account, folder, validity, lastUID)
}

// ErrAccountGone is returned when a sync step reaches an account that was removed meanwhile.
var ErrAccountGone = errors.New("the account was removed")

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// A cursor is written only for an account that exists, so a late sync cannot recreate one.
func setPosition(x execer, account, folder string, validity, lastUID uint32) error {
	res, err := x.Exec(`INSERT INTO sync_state(account, folder, uidvalidity, last_uid)
	 SELECT ?,?,?,? WHERE EXISTS (SELECT 1 FROM accounts WHERE id=?)
	 ON CONFLICT(account, folder) DO UPDATE SET uidvalidity=excluded.uidvalidity, last_uid=excluded.last_uid`,
		account, folder, validity, lastUID, account)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAccountGone
	}
	return nil
}

// BeginRebuild discards leftovers of an earlier failed rebuild of a folder.
func (s *Store) BeginRebuild(account, folder string) error {
	for _, q := range []string{`DELETE FROM messages WHERE account=? AND folder=? AND live=0`, `DELETE FROM folder_refs WHERE account=? AND folder=? AND live=0`} {
		if _, err := s.db.Exec(q, account, folder); err != nil {
			return err
		}
	}
	return nil
}

// CommitRebuild replaces the folder's live mail with the staged mail and moves
// the cursor in one transaction, so a failure before this point loses nothing.
func (s *Store) CommitRebuild(account, folder string, validity, lastUID uint32) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// A message this folder held that another folder also holds moves to that folder instead of vanishing.
	type move struct {
		id               int64
		folder           string
		uidvalidity, uid uint32
	}
	var moves []move
	rows, err := tx.Query(`SELECT m.id, r.folder, r.uidvalidity, r.uid FROM messages m
	 JOIN folder_refs r ON r.account=m.account AND r.message_id=m.message_id AND r.live=1 AND r.folder != m.folder
	 WHERE m.account=? AND m.folder=? AND m.live=1 AND m.message_id != ''
	 AND r.rowid = (SELECT MIN(r2.rowid) FROM folder_refs r2 WHERE r2.account=m.account AND r2.message_id=m.message_id AND r2.live=1 AND r2.folder != m.folder)`,
		account, folder)
	if err != nil {
		return err
	}
	for rows.Next() {
		var mv move
		if err := rows.Scan(&mv.id, &mv.folder, &mv.uidvalidity, &mv.uid); err != nil {
			rows.Close()
			return err
		}
		moves = append(moves, mv)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, mv := range moves {
		if _, err := tx.Exec(`DELETE FROM folder_refs WHERE account=? AND folder=? AND uidvalidity=? AND uid=?`, account, mv.folder, mv.uidvalidity, mv.uid); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET folder=?, uidvalidity=?, uid=? WHERE id=?`, mv.folder, mv.uidvalidity, mv.uid, mv.id); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`DELETE FROM messages WHERE account=? AND folder=? AND live=1`,
		`DELETE FROM folder_refs WHERE account=? AND folder=? AND live=1`,
	} {
		if _, err := tx.Exec(q, account, folder); err != nil {
			return err
		}
	}
	// A rebuilt copy of a message another folder holds live becomes a membership of that message.
	if _, err := tx.Exec(`INSERT OR IGNORE INTO folder_refs(account, message_id, folder, uidvalidity, uid, live)
	 SELECT account, message_id, folder, uidvalidity, uid, 1 FROM messages
	 WHERE account=? AND folder=? AND live=0 AND message_id != ''
	 AND message_id IN (SELECT message_id FROM messages WHERE account=? AND live=1)`, account, folder, account); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM messages WHERE account=? AND folder=? AND live=0 AND message_id != ''
	 AND message_id IN (SELECT message_id FROM messages WHERE account=? AND live=1)`, account, folder, account); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE folder_refs SET live=1 WHERE account=? AND folder=? AND live=0`, account, folder); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE messages SET live=1 WHERE account=? AND folder=? AND live=0`, account, folder); err != nil {
		return err
	}
	if err := setPosition(tx, account, folder, validity, lastUID); err != nil {
		return err
	}
	return tx.Commit()
}

// MessageCount counts live messages.
func (s *Store) MessageCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE live=1`).Scan(&n)
	return n, err
}

type Conversation struct {
	ID           string    `json:"id"`
	Account      string    `json:"account"`
	AccountID    string    `json:"account_id"`
	Subject      string    `json:"subject"`
	Participants []string  `json:"participants"`
	LastFrom     string    `json:"last_from"`
	LastAt       time.Time `json:"last_at"`
	Count        int       `json:"message_count"`
	Snippet      string    `json:"snippet"`
}

type ChatMessage struct {
	ID       int64     `json:"id"`
	From     string    `json:"from"`
	FromAddr string    `json:"from_addr"`
	SentAt   time.Time `json:"sent_at"`
	Subject  string    `json:"subject"`
	Body     string    `json:"body"`
}

func convID(account, thread string) string {
	h := sha256.Sum256([]byte(account + "\x00" + thread))
	return hex.EncodeToString(h[:12])
}

const convSelect = `
SELECT m.account, m.thread_key,
  (SELECT subject FROM messages f WHERE f.account=m.account AND f.thread_key=m.thread_key AND f.live=1 ORDER BY sent_at ASC, id ASC LIMIT 1),
  MAX(m.sent_at), COUNT(*),
  (SELECT CASE WHEN from_name != '' THEN from_name ELSE from_addr END FROM messages l WHERE l.account=m.account AND l.thread_key=m.thread_key AND l.live=1 ORDER BY sent_at DESC, id DESC LIMIT 1),
  (SELECT substr(body,1,140) FROM messages l WHERE l.account=m.account AND l.thread_key=m.thread_key AND l.live=1 ORDER BY sent_at DESC, id DESC LIMIT 1),
  (SELECT json_group_array(n) FROM (SELECT CASE WHEN from_name != '' THEN from_name ELSE from_addr END AS n FROM messages p
     WHERE p.account=m.account AND p.thread_key=m.thread_key AND p.live=1 GROUP BY n ORDER BY MIN(p.sent_at), MIN(p.id)))
FROM messages m WHERE m.live=1 `

// queryer is what a connection and a read transaction both offer.
type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func accountNames(q queryer) map[string]string {
	out := map[string]string{}
	rows, err := q.Query(`SELECT id, name FROM accounts`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			out[id] = name
		}
	}
	return out
}

func (s *Store) scanConv(rows *sql.Rows) ([]Conversation, error) { return scanConv(s.db, rows) }

func scanConv(q queryer, rows *sql.Rows) ([]Conversation, error) {
	out := []Conversation{}
	for rows.Next() {
		var c Conversation
		var thread, parts string
		var at int64
		if err := rows.Scan(&c.AccountID, &thread, &c.Subject, &at, &c.Count, &c.LastFrom, &c.Snippet, &parts); err != nil {
			return nil, err
		}
		c.ID = convID(c.AccountID, thread)
		c.LastAt = time.Unix(at, 0).UTC()
		if err := json.Unmarshal([]byte(parts), &c.Participants); err != nil {
			return nil, err
		}
		c.Snippet = strings.Join(strings.Fields(c.Snippet), " ")
		out = append(out, c)
	}
	err := rows.Err()
	rows.Close() // the single connection must be free before the accounts query
	if err != nil {
		return nil, err
	}
	names := accountNames(q)
	for i := range out {
		if out[i].Account = names[out[i].AccountID]; out[i].Account == "" {
			out[i].Account = out[i].AccountID
		}
	}
	return out, nil
}

// Conversations lists threads, newest activity first; an empty account means all.
func (s *Store) Conversations(account string, limit, offset int) ([]Conversation, error) {
	q, args := convSelect, []any{}
	if account != "" {
		q += `AND m.account=? `
		args = append(args, account)
	}
	rows, err := s.db.Query(q+`GROUP BY m.account, m.thread_key ORDER BY MAX(m.sent_at) DESC, m.account, m.thread_key LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	return s.scanConv(rows)
}

// ConversationMessages returns a thread's messages oldest first; ok is false for an unknown id.
func (s *Store) ConversationMessages(id string) (msgs []ChatMessage, ok bool, err error) {
	rows, err := s.db.Query(`SELECT id, from_name, from_addr, sent_at, subject, body FROM messages WHERE conv_id=? AND live=1 ORDER BY sent_at ASC, id ASC`, id)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	msgs = []ChatMessage{}
	for rows.Next() {
		var m ChatMessage
		var at int64
		if err := rows.Scan(&m.ID, &m.From, &m.FromAddr, &at, &m.Subject, &m.Body); err != nil {
			return nil, false, err
		}
		m.SentAt = time.Unix(at, 0).UTC()
		msgs = append(msgs, m)
	}
	return msgs, len(msgs) > 0, rows.Err()
}

type SearchHit struct {
	Conversation Conversation `json:"conversation"`
	Snippet      string       `json:"snippet"`
}

var ErrBadQuery = errors.New("query has no searchable words")

// ftsQuery turns user text into a safe FTS5 query: every word is quoted so
// operators and punctuation never reach the FTS5 parser.
func ftsQuery(q string) (string, error) {
	var parts []string
	for _, w := range strings.FieldsFunc(q, func(r rune) bool {
		return !(r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 127)
	}) {
		parts = append(parts, `"`+w+`"`)
	}
	if len(parts) == 0 {
		return "", ErrBadQuery
	}
	return strings.Join(parts, " "), nil
}

// Search finds conversations holding every word of q in a subject, sender or
// body. Each conversation appears once, with the snippet of its best-matching
// message taken from whichever column matched.
// betweenSearchReads runs after the ranked read and before the snippet and conversation reads; a test uses
// it to start a writer exactly there.
var betweenSearchReads = func() {}

func (s *Store) Search(q string, limit int) ([]SearchHit, error) {
	fq, err := ftsQuery(q)
	if err != nil {
		return nil, err
	}
	// FTS5 auxiliary functions cannot run inside a window, so messages stream in
	// rank order and the first (best) one of each conversation is kept until
	// `limit` conversations are found; the limit never hides a conversation
	// behind many matches of another.
	// One read transaction, so a rebuild, removal or thread merge between the ranked read and the
	// snippet and conversation reads cannot make a hit vanish or fail.
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT m.id, m.account, m.thread_key
	   FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid
	   WHERE messages_fts MATCH ? AND m.live=1 ORDER BY bm25(messages_fts)`, fq)
	if err != nil {
		return nil, err
	}
	type hit struct {
		id              int64
		account, thread string
		snip            string
	}
	var hits []hit
	seen := map[string]bool{}
	for len(hits) < limit && rows.Next() {
		var h hit
		if err := rows.Scan(&h.id, &h.account, &h.thread); err != nil {
			rows.Close()
			return nil, err
		}
		if k := h.account + "\x00" + h.thread; !seen[k] {
			seen[k] = true
			hits = append(hits, h)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	betweenSearchReads()
	out := []SearchHit{}
	for _, h := range hits {
		if err := tx.QueryRow(`SELECT snippet(messages_fts, -1, '[', ']', '…', 12) FROM messages_fts WHERE messages_fts MATCH ? AND rowid=?`, fq, h.id).Scan(&h.snip); err != nil {
			return nil, err
		}
		cr, err := tx.Query(convSelect+`AND m.account=? AND m.thread_key=? GROUP BY m.account, m.thread_key`, h.account, h.thread)
		if err != nil {
			return nil, err
		}
		cs, err := scanConv(tx, cr)
		if err != nil {
			return nil, err
		}
		if len(cs) == 1 {
			out = append(out, SearchHit{Conversation: cs[0], Snippet: h.snip})
		}
	}
	return out, nil
}

// AllMessages returns every live message, oldest first, for export.
func (s *Store) AllMessages() ([]Message, error) { return allMessagesFrom(s.db) }

func allMessagesFrom(q queryer) ([]Message, error) {
	rows, err := q.Query(`SELECT account, folder, uidvalidity, uid, message_id, thread_key, subject, from_name, from_addr, sent_at, body
	 FROM messages WHERE live=1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var at int64
		if err := rows.Scan(&m.Account, &m.Folder, &m.UIDValidity, &m.UID, &m.MessageID, &m.ThreadKey, &m.Subject, &m.FromName, &m.FromAddr, &at, &m.Body); err != nil {
			return nil, err
		}
		m.SentAt = time.Unix(at, 0).UTC()
		out = append(out, m)
	}
	return out, rows.Err()
}

type SyncState struct {
	Account, Folder      string
	UIDValidity, LastUID uint32
}

func (s *Store) SyncStates() ([]SyncState, error) { return syncStatesFrom(s.db) }

func syncStatesFrom(q queryer) ([]SyncState, error) {
	rows, err := q.Query(`SELECT account, folder, uidvalidity, last_uid FROM sync_state ORDER BY account, folder`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncState
	for rows.Next() {
		var st SyncState
		if err := rows.Scan(&st.Account, &st.Folder, &st.UIDValidity, &st.LastUID); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// FolderRef is a folder that also holds a message already stored under another folder.
type FolderRef struct {
	Account, MessageID, Folder string
	UIDValidity, UID           uint32
}

// Snapshot is the whole visible state of the hub read at one moment.
type Snapshot struct {
	Accounts []Account
	Messages []Message
	Refs     []FolderRef
	Sync     []SyncState
	// Owned names the vault entries the restore creates; they become hub-owned in the same transaction.
	Owned []string
}

// Snapshot reads accounts, mail, folder memberships and sync positions in one transaction, so a sync that
// finishes meanwhile cannot leave mail without its position or the reverse.
func (s *Store) Snapshot() (Snapshot, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()
	var sn Snapshot
	if sn.Accounts, err = accountsFrom(tx); err != nil {
		return sn, err
	}
	if sn.Messages, err = allMessagesFrom(tx); err != nil {
		return sn, err
	}
	rows, err := tx.Query(`SELECT account, message_id, folder, uidvalidity, uid FROM folder_refs WHERE live=1 ORDER BY account, folder, uid`)
	if err != nil {
		return sn, err
	}
	for rows.Next() {
		var r FolderRef
		if err := rows.Scan(&r.Account, &r.MessageID, &r.Folder, &r.UIDValidity, &r.UID); err != nil {
			rows.Close()
			return sn, err
		}
		sn.Refs = append(sn.Refs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return sn, err
	}
	sn.Sync, err = syncStatesFrom(tx)
	return sn, err
}

// Restore writes a snapshot into the store in one transaction: it is applied whole or not at all. It
// reports how many messages were new.
func (s *Store) Restore(sn Snapshot) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, a := range sn.Accounts {
		if err := upsertAccount(tx, a); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM seed_removed WHERE id=?`, a.ID); err != nil {
			return 0, err
		}
	}
	n := 0
	for _, m := range sn.Messages {
		ok, err := addMessage(tx, m)
		if err != nil {
			return 0, err
		}
		if ok {
			n++
		}
	}
	for _, r := range sn.Refs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO folder_refs(account, message_id, folder, uidvalidity, uid, live)
		 SELECT ?,?,?,?,?,1 WHERE EXISTS (SELECT 1 FROM messages WHERE account=? AND message_id=? AND live=1)`,
			r.Account, r.MessageID, r.Folder, r.UIDValidity, r.UID, r.Account, r.MessageID); err != nil {
			return 0, err
		}
	}
	for _, p := range sn.Sync {
		if err := setPosition(tx, p.Account, p.Folder, p.UIDValidity, p.LastUID); err != nil {
			return 0, err
		}
	}
	for _, name := range sn.Owned {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO owned_secrets(name) VALUES (?)`, name); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM pending_cleanup WHERE name=?`, name); err != nil {
			return 0, err
		}
	}
	return n, tx.Commit()
}
