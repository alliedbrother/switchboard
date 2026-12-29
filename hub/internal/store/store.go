// Package store keeps every synced message in SQLite and searches it with FTS5.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY,
  account TEXT NOT NULL,
  folder TEXT NOT NULL,
  uidvalidity INTEGER NOT NULL,
  uid INTEGER NOT NULL,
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
CREATE INDEX IF NOT EXISTS messages_thread ON messages(account, thread_key);
CREATE INDEX IF NOT EXISTS messages_conv ON messages(conv_id);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  subject, sender, body, tokenize='unicode61 remove_diacritics 2');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, subject, sender, body) VALUES (new.id, new.subject, new.from_name || ' ' || new.from_addr, new.body);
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
	// One writer connection keeps SQLite from returning SQLITE_BUSY between sync and API writes.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

type Message struct {
	Account, Folder      string
	UIDValidity, UID     uint32
	MessageID, ThreadKey string
	Subject              string
	FromName, FromAddr   string
	SentAt               time.Time
	Body                 string
}

// AddMessage stores a message; it reports false when the message was already stored.
func (s *Store) AddMessage(m Message) (bool, error) {
	res, err := s.db.Exec(`INSERT OR IGNORE INTO messages
	 (account, folder, uidvalidity, uid, message_id, thread_key, conv_id, subject, from_name, from_addr, sent_at, body)
	 VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.Account, m.Folder, m.UIDValidity, m.UID, m.MessageID, m.ThreadKey, convID(m.Account, m.ThreadKey), m.Subject, m.FromName, m.FromAddr, m.SentAt.Unix(), m.Body)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ThreadKeyFor returns the thread of an already stored message-id, or "".
func (s *Store) ThreadKeyFor(account, messageID string) (string, error) {
	var k string
	err := s.db.QueryRow(`SELECT thread_key FROM messages WHERE account=? AND message_id=? LIMIT 1`, account, messageID).Scan(&k)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return k, err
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
	_, err := s.db.Exec(`INSERT INTO sync_state(account, folder, uidvalidity, last_uid) VALUES (?,?,?,?)
	 ON CONFLICT(account, folder) DO UPDATE SET uidvalidity=excluded.uidvalidity, last_uid=excluded.last_uid`,
		account, folder, validity, lastUID)
	return err
}

// ResetFolder drops a folder's messages after the server changed its UID validity.
func (s *Store) ResetFolder(account, folder string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE account=? AND folder=?)`, account, folder); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM messages WHERE account=? AND folder=?`, account, folder); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sync_state WHERE account=? AND folder=?`, account, folder); err != nil {
		return err
	}
	return tx.Commit()
}

type Conversation struct {
	ID           string    `json:"id"`
	Account      string    `json:"account"`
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
  (SELECT subject FROM messages f WHERE f.account=m.account AND f.thread_key=m.thread_key ORDER BY sent_at ASC, id ASC LIMIT 1),
  MAX(m.sent_at), COUNT(*),
  (SELECT CASE WHEN from_name != '' THEN from_name ELSE from_addr END FROM messages l WHERE l.account=m.account AND l.thread_key=m.thread_key ORDER BY sent_at DESC, id DESC LIMIT 1),
  (SELECT substr(body,1,140) FROM messages l WHERE l.account=m.account AND l.thread_key=m.thread_key ORDER BY sent_at DESC, id DESC LIMIT 1),
  (SELECT group_concat(DISTINCT CASE WHEN from_name != '' THEN from_name ELSE from_addr END) FROM messages p WHERE p.account=m.account AND p.thread_key=m.thread_key)
FROM messages m `

func scanConv(rows *sql.Rows) ([]Conversation, error) {
	defer rows.Close()
	out := []Conversation{}
	for rows.Next() {
		var c Conversation
		var thread, parts string
		var at int64
		if err := rows.Scan(&c.Account, &thread, &c.Subject, &at, &c.Count, &c.LastFrom, &c.Snippet, &parts); err != nil {
			return nil, err
		}
		c.ID = convID(c.Account, thread)
		c.LastAt = time.Unix(at, 0).UTC()
		c.Participants = strings.Split(parts, ",")
		c.Snippet = strings.Join(strings.Fields(c.Snippet), " ")
		out = append(out, c)
	}
	return out, rows.Err()
}

// Conversations lists threads, newest activity first.
func (s *Store) Conversations(limit, offset int) ([]Conversation, error) {
	rows, err := s.db.Query(convSelect+` GROUP BY m.account, m.thread_key ORDER BY MAX(m.sent_at) DESC, m.account, m.thread_key LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	return scanConv(rows)
}

// ConversationMessages returns a thread's messages oldest first; ok is false for an unknown id.
func (s *Store) ConversationMessages(id string) (msgs []ChatMessage, ok bool, err error) {
	rows, err := s.db.Query(`SELECT id, from_name, from_addr, sent_at, subject, body FROM messages WHERE conv_id=? ORDER BY sent_at ASC, id ASC`, id)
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

// Search finds conversations holding every word of q in a subject, sender or body.
func (s *Store) Search(q string, limit int) ([]SearchHit, error) {
	fq, err := ftsQuery(q)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT m.account, m.thread_key, m.id,
	   snippet(messages_fts, 2, '[', ']', '…', 12), bm25(messages_fts)
	 FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid
	 WHERE messages_fts MATCH ? ORDER BY bm25(messages_fts) LIMIT ?`, fq, limit*5)
	if err != nil {
		return nil, err
	}
	type hit struct{ account, thread, snip string }
	var hits []hit
	seen := map[string]bool{}
	for rows.Next() {
		var h hit
		var id int64
		var rank float64
		if err := rows.Scan(&h.account, &h.thread, &id, &h.snip, &rank); err != nil {
			rows.Close()
			return nil, err
		}
		if k := h.account + "\x00" + h.thread; !seen[k] && len(hits) < limit {
			seen[k] = true
			hits = append(hits, h)
		}
	}
	rows.Close()
	out := []SearchHit{}
	for _, h := range hits {
		cr, err := s.db.Query(convSelect+` WHERE m.account=? AND m.thread_key=? GROUP BY m.account, m.thread_key`, h.account, h.thread)
		if err != nil {
			return nil, err
		}
		cs, err := scanConv(cr)
		if err != nil {
			return nil, err
		}
		if len(cs) == 1 {
			out = append(out, SearchHit{Conversation: cs[0], Snippet: h.snip})
		}
	}
	return out, nil
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func randomToken(nbytes int) (string, error) {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NewPairingCode creates a single-use code. Only its hash is stored.
func (s *Store) NewPairingCode(ttl time.Duration, now time.Time) (string, error) {
	// 10 random bytes in base-32-like digits: not guessable inside the ttl.
	raw, err := randomToken(10)
	if err != nil {
		return "", err
	}
	code := strings.ToUpper(raw[:5] + "-" + raw[5:10] + "-" + raw[10:15])
	_, err = s.db.Exec(`INSERT INTO pairing_codes(code_hash, expires_at) VALUES (?,?)`, hashToken(code), now.Add(ttl).Unix())
	return code, err
}

var ErrBadCode = errors.New("pairing code is invalid, used or expired")

// Redeem exchanges a pairing code for a new per-device token, once.
func (s *Store) Redeem(code, deviceName string, now time.Time) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	res, err := s.db.Exec(`UPDATE pairing_codes SET used=1 WHERE code_hash=? AND used=0 AND expires_at>?`, hashToken(code), now.Unix())
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrBadCode
	}
	tok, err := randomToken(32)
	if err != nil {
		return "", err
	}
	if _, err := s.db.Exec(`INSERT INTO devices(name, token_hash, created_at) VALUES (?,?,?)`, deviceName, hashToken(tok), now.Unix()); err != nil {
		return "", err
	}
	return tok, nil
}

func (s *Store) ValidToken(tok string) bool {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE token_hash=? AND revoked=0`, hashToken(tok)).Scan(&n)
	return err == nil && n > 0
}

func (s *Store) RevokeDevice(id int64) error {
	_, err := s.db.Exec(`UPDATE devices SET revoked=1 WHERE id=?`, id)
	return err
}

type Device struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	Revoked   bool      `json:"revoked"`
}

func (s *Store) Devices() ([]Device, error) {
	rows, err := s.db.Query(`SELECT id, name, created_at, revoked FROM devices ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		var d Device
		var at int64
		if err := rows.Scan(&d.ID, &d.Name, &at, &d.Revoked); err != nil {
			return nil, err
		}
		d.CreatedAt = time.Unix(at, 0).UTC()
		out = append(out, d)
	}
	return out, rows.Err()
}
