package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// ErrBadToken covers unknown and revoked tokens alike, so a caller cannot tell them apart.
var ErrBadToken = errors.New("unauthorized")

type Token struct {
	Machine, CreatedAt, RevokedAt string
}

func digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// AddToken returns a new token for machine. Only its digest is stored.
func (s *Store) AddToken(machine string) (string, error) {
	var raw [32]byte
	rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	n, err := s.affected(`insert into tokens (machine, sha256, created_at) values (?, ?, ?)
		on conflict(machine) do update set sha256 = excluded.sha256, created_at = excluded.created_at, revoked_at = null
		where tokens.revoked_at is not null`, machine, digest(token), stamp(time.Now()))
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", fmt.Errorf("%s already has a token; revoke it first", machine)
	}
	return token, nil
}

func (s *Store) RevokeToken(machine string) error {
	n, err := s.affected(`update tokens set revoked_at = ? where machine = ? and revoked_at is null`, stamp(time.Now()), machine)
	if err == nil && n == 0 {
		return fmt.Errorf("%s has no active token", machine)
	}
	return err
}

func (s *Store) Tokens() ([]Token, error) {
	rows, err := s.DB.Query(`select machine, created_at, coalesce(revoked_at, '') from tokens order by machine`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var t Token
		if err := rows.Scan(&t.Machine, &t.CreatedAt, &t.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Machine names the machine a live token belongs to.
func (s *Store) Machine(token string) (string, error) {
	var machine string
	err := s.DB.QueryRow(`select machine from tokens where sha256 = ? and revoked_at is null`, digest(token)).Scan(&machine)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrBadToken
	}
	return machine, err
}
