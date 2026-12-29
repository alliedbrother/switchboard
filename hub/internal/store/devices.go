package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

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
	raw, err := randomToken(8)
	if err != nil {
		return "", err
	}
	code := strings.ToUpper(raw[:5] + "-" + raw[5:10] + "-" + raw[10:15])
	_, err = s.db.Exec(`INSERT INTO pairing_codes(code_hash, expires_at) VALUES (?,?)`, hashToken(code), now.Add(ttl).Unix())
	return code, err
}

var ErrBadCode = errors.New("pairing code is invalid, used or expired")

// Redeem exchanges a pairing code for a new per-device token, once. Marking
// the code used and issuing the token are one transaction, so a failure
// cannot spend a code without giving the device its credentials.
func (s *Store) Redeem(code, deviceName string, now time.Time) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	tok, err := randomToken(32)
	if err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE pairing_codes SET used=1 WHERE code_hash=? AND used=0 AND expires_at>?`, hashToken(code), now.Unix())
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrBadCode
	}
	if _, err := tx.Exec(`INSERT INTO devices(name, token_hash, created_at) VALUES (?,?,?)`, deviceName, hashToken(tok), now.Unix()); err != nil {
		return "", err
	}
	return tok, tx.Commit()
}

// DeviceForToken returns the id of the active device holding tok.
func (s *Store) DeviceForToken(tok string) (int64, bool) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM devices WHERE token_hash=? AND revoked=0`, hashToken(tok)).Scan(&id)
	return id, err == nil
}

func (s *Store) ValidToken(tok string) bool { _, ok := s.DeviceForToken(tok); return ok }

// RevokeDevice cancels a device's token; it reports false for an unknown or already revoked id.
func (s *Store) RevokeDevice(id int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE devices SET revoked=1 WHERE id=? AND revoked=0`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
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
