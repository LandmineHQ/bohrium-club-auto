package store

import (
	"database/sql"
	"errors"
	"strings"
)

// Meta is the small key/value side table used for operational state that is not
// tied to an account, such as the last desktop update probe result. Rows are
// plain text; callers own their own JSON encoding.

// GetMeta returns the stored value for key and whether it exists.
func (s *Store) GetMeta(key string) (string, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false, errors.New("meta key is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var value string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// SetMeta inserts or replaces the value stored under key.
func (s *Store) SetMeta(key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("meta key is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO meta(key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// DeleteMeta removes the row stored under key. A missing row is not an error.
func (s *Store) DeleteMeta(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("meta key is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM meta WHERE key = ?`, key)
	return err
}
