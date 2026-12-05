package store

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

func (s *Store) firstAccount() *Account {
	accounts, err := s.ListAccounts()
	if err != nil || len(accounts) == 0 {
		return nil
	}
	return &accounts[0]
}

// GetAuth returns the credentials of the primary/first account (backward compatibility for tests).
func (s *Store) GetAuth() AuthState {
	if a := s.firstAccount(); a != nil {
		return a.AuthState()
	}
	return AuthState{}
}

// StoreID returns the primary/first account's StoreID.
func (s *Store) StoreID() string {
	if a := s.firstAccount(); a != nil {
		return a.StoreID
	}
	return ""
}

// SetAuth upserts credentials into the accounts table (backward compatibility for tests & login flows).
func (s *Store) SetAuth(auth AuthState) error {
	_, _, err := s.UpsertAccountFromAuth(auth, "")
	return err
}

// ClearAuth removes the primary/first account (backward compatibility).
func (s *Store) ClearAuth() error {
	if a := s.firstAccount(); a != nil {
		return s.DeleteAccount(a.ID)
	}
	return nil
}

// GetLastScheduledDay returns the last scheduled check-in day of the primary/first account.
func (s *Store) GetLastScheduledDay() string {
	if a := s.firstAccount(); a != nil {
		return a.LastScheduledDay
	}
	return ""
}

// SetLastScheduledDay updates the primary/first account's last scheduled check-in day.
func (s *Store) SetLastScheduledDay(day, summary string) error {
	if a := s.firstAccount(); a != nil {
		return s.UpdateAccountCheckin(a.ID, day, summary)
	}
	return nil
}

// GetSummary returns the primary/first account's last scheduled check-in metadata.
func (s *Store) GetSummary() (lastDay string, lastAt time.Time, summary string) {
	if a := s.firstAccount(); a != nil {
		return a.LastScheduledDay, a.LastRunAt, a.LastRunSummary
	}
	return "", time.Time{}, ""
}

// AccountScope binds Store operations to one specific account ID.
type AccountScope struct {
	root      *Store
	accountID string
}

// ForAccount returns a scoped view for a specific persisted account.
func (s *Store) ForAccount(accountID string) *AccountScope {
	return &AccountScope{root: s, accountID: strings.TrimSpace(accountID)}
}

func (a *AccountScope) AccountID() string { return a.accountID }

func (a *AccountScope) GetAuth() AuthState {
	acc, ok, err := a.root.GetAccount(a.accountID)
	if err != nil || !ok {
		return AuthState{}
	}
	return acc.AuthState()
}

func (a *AccountScope) StoreID() string {
	acc, ok, err := a.root.GetAccount(a.accountID)
	if err != nil || !ok {
		return ""
	}
	return acc.StoreID
}

// SetAuth updates the credentials of this persisted account. It never inserts: if the account was
// deleted while a refresh was in flight, the late write-back reports the deletion instead of
// resurrecting the row with new settings and a new storeId.
func (a *AccountScope) SetAuth(auth AuthState) error {
	a.root.mu.Lock()
	defer a.root.mu.Unlock()

	acc, ok, err := a.root.GetAccount(a.accountID)
	if err != nil {
		return err
	}
	if !ok || acc == nil {
		return fmt.Errorf("账号不存在: %s", a.accountID)
	}
	if auth.UserID == 0 {
		auth.UserID = acc.UserID
	} else if acc.UserID > 0 && acc.UserID != auth.UserID {
		return fmt.Errorf("账号身份已变化，请重新登录")
	}
	_, err = a.root.updateAccountFromAuthLocked(acc, auth, "")
	return err
}

func (a *AccountScope) ClearAuth() error {
	return a.root.DeleteAccount(a.accountID)
}

func (a *AccountScope) AppendLog(entry RunLog) error {
	if entry.AccountID == "" {
		entry.AccountID = a.accountID
	}
	if acc, ok, err := a.root.GetAccount(a.accountID); err == nil && ok {
		if entry.AccountUID == 0 {
			entry.AccountUID = acc.UserID
		}
		if entry.Nickname == "" {
			entry.Nickname = acc.DisplayName()
		}
	}
	return a.root.AppendLog(entry)
}

// LoginScope is a short-lived AccountStore used exclusively during new/re-login flows.
// Calling SetAuth upserts the authenticated user into accounts (PoolEnabled=false for brand-new accounts).
type LoginScope struct {
	mu      sync.Mutex
	root    *Store
	label   string
	result  *Account
	created bool
}

// ForLogin creates a temporary LoginScope to capture an incoming Bohrium login into SQLite.
func (s *Store) ForLogin(label string) *LoginScope {
	return &LoginScope{root: s, label: strings.TrimSpace(label)}
}

func (l *LoginScope) GetAuth() AuthState {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.result != nil {
		return l.result.AuthState()
	}
	return AuthState{}
}

func (l *LoginScope) StoreID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.result != nil {
		return l.result.StoreID
	}
	return ""
}

func (l *LoginScope) SetAuth(auth AuthState) error {
	acc, created, err := l.root.UpsertAccountFromAuth(auth, l.label)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.result = acc
	l.created = created
	l.mu.Unlock()
	return nil
}

func (l *LoginScope) ClearAuth() error { return nil }

func (l *LoginScope) AppendLog(entry RunLog) error {
	l.mu.Lock()
	res := l.result
	l.mu.Unlock()
	if res != nil {
		if entry.AccountID == "" {
			entry.AccountID = res.ID
		}
		if entry.AccountUID == 0 {
			entry.AccountUID = res.UserID
		}
		if entry.Nickname == "" {
			entry.Nickname = res.DisplayName()
		}
	}
	return l.root.AppendLog(entry)
}

// Result returns the upserted account and whether it was newly created.
func (l *LoginScope) Result() (*Account, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.result == nil {
		return nil, false
	}
	cp := *l.result
	return &cp, l.created
}
