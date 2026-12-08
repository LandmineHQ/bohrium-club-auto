package store

import (
	"fmt"
	"strings"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
)

// DeviceProfileStore is the optional capability a credential store can offer for
// reading and changing a persisted account's device fingerprint. It is separate
// from AccountStore so existing test fakes keep compiling: callers that need a
// profile assert for this interface and fall back to the documented default when
// the store does not implement it.
type DeviceProfileStore interface {
	// DeviceProfileForAccount returns the stored profile. ok is false when the
	// account does not exist.
	DeviceProfileForAccount(accountID string) (deviceprofile.Profile, bool, error)
	// UpdateAccountDeviceProfile validates and persists a profile, returning the
	// refreshed account. It is the only way an existing profile changes; a random
	// draw is a candidate the caller must persist explicitly, so no store-level
	// shortcut can apply one behind the operator's back.
	UpdateAccountDeviceProfile(accountID string, profile deviceprofile.Profile) (*Account, error)
}

// DeviceProfileForAccount reads one account's persisted device profile.
func (s *Store) DeviceProfileForAccount(accountID string) (deviceprofile.Profile, bool, error) {
	id := strings.TrimSpace(accountID)
	if id == "" {
		return deviceprofile.Profile{}, false, nil
	}
	var raw string
	err := s.db.QueryRow(`SELECT device_profile_json FROM accounts WHERE id = ?`, id).Scan(&raw)
	if err != nil {
		if isErrNoRows(err) {
			return deviceprofile.Profile{}, false, nil
		}
		return deviceprofile.Profile{}, false, err
	}
	profile, err := decodeDeviceProfile(raw)
	if err != nil {
		return deviceprofile.Profile{}, true, err
	}
	return profile, true, nil
}

// UpdateAccountDeviceProfile persists an operator-supplied profile. Validation
// happens here as well as in the HTTP handler: the store must never write a value
// the client could not have produced.
func (s *Store) UpdateAccountDeviceProfile(accountID string, profile deviceprofile.Profile) (*Account, error) {
	id := strings.TrimSpace(accountID)
	normalized := profile.Normalize()
	if err := normalized.Validate(); err != nil {
		return nil, err
	}
	encoded, err := encodeDeviceProfile(normalized)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(
		`UPDATE accounts SET device_profile_json = ?, updated_at = ? WHERE id = ?`,
		encoded, time.Now().UTC().Unix(), id,
	)
	if err != nil {
		return nil, fmt.Errorf("update account %s device profile: %w", id, err)
	}
	if affected, err := result.RowsAffected(); err == nil && affected == 0 {
		return nil, fmt.Errorf("账号不存在: %s", id)
	}
	updated, ok, err := s.GetAccount(id)
	if err != nil {
		return nil, err
	}
	if !ok || updated == nil {
		return nil, fmt.Errorf("账号不存在: %s", id)
	}
	return updated, nil
}

// DecodeDeviceProfileJSON exposes the stored encoding to callers that already
// hold the raw column, such as the account export path.
func DecodeDeviceProfileJSON(raw string) (deviceprofile.Profile, error) {
	return decodeDeviceProfile(raw)
}

// EncodeDeviceProfileJSON is the inverse of DecodeDeviceProfileJSON.
func EncodeDeviceProfileJSON(p deviceprofile.Profile) (string, error) {
	return encodeDeviceProfile(p)
}

var _ DeviceProfileStore = (*Store)(nil)
