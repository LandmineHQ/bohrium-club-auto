package bohrium

import (
	"context"
	"strings"
	"sync"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/desktopcompat"
	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/store"
)

// Manager coordinates multiple isolated Bohrium accounts backed by the shared SQLite Store.
// Each account gets its own Client instance with isolated credentials, persistent UUIDv4 StoreID,
// and live SciX model catalog cache.
type Manager struct {
	http          *chromehttp.Client
	cfg           *config.Manager
	store         *store.Store
	sharedCatalog *sharedCatalogCache

	mu        sync.RWMutex
	endpoints Endpoints
	clients   map[string]*Client

	// refreshMu guards refreshing, the set of in-flight single-account live
	// balance queries. A manual query, an account-detail load and a
	// settlement-driven refresh often coincide; they must share one upstream call
	// so a slower older response cannot overwrite a newer snapshot.
	refreshMu  sync.Mutex
	refreshing map[string]*balanceRefreshCall
}

// balanceRefreshCall is one in-flight shareable live balance query.
type balanceRefreshCall struct {
	done   chan struct{}
	assets *PointsAndCapacity
	err    error
}

// NewManager creates a multi-account Bohrium client manager.
func NewManager(httpClient *chromehttp.Client, cfg *config.Manager, st *store.Store) *Manager {
	return &Manager{
		http:          httpClient,
		cfg:           cfg,
		store:         st,
		sharedCatalog: &sharedCatalogCache{},
		endpoints:     defaultEndpoints(),
		clients:       make(map[string]*Client),
		refreshing:    make(map[string]*balanceRefreshCall),
	}
}

// Store returns the underlying multi-account SQLite store.
func (m *Manager) Store() *store.Store {
	return m.store
}

// WebHTTPClient returns the shared Chrome-fingerprinted HTTP transport.
func (m *Manager) WebHTTPClient() *chromehttp.Client {
	return m.http
}

// SetEndpoints overrides upstream base URLs on all existing and future per-account clients (for testing).
func (m *Manager) SetEndpoints(ep Endpoints) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ep.ClubBase != "" {
		m.endpoints.ClubBase = strings.TrimRight(ep.ClubBase, "/")
	}
	if ep.PlatformBase != "" {
		m.endpoints.PlatformBase = strings.TrimRight(ep.PlatformBase, "/")
	}
	if ep.WWWBase != "" {
		m.endpoints.WWWBase = strings.TrimRight(ep.WWWBase, "/")
	}
	if ep.SBCloudBase != "" {
		m.endpoints.SBCloudBase = strings.TrimRight(ep.SBCloudBase, "/")
	}
	if ep.AgentBase != "" {
		m.endpoints.AgentBase = strings.TrimRight(ep.AgentBase, "/")
	}
	if ep.SigmaLLMBase != "" {
		m.endpoints.SigmaLLMBase = strings.TrimRight(ep.SigmaLLMBase, "/")
	}
	if ep.CDNBase != "" {
		m.endpoints.CDNBase = strings.TrimRight(ep.CDNBase, "/")
	}
	for _, cli := range m.clients {
		cli.SetEndpoints(m.endpoints)
	}
}

// Endpoints returns a copy of the base URLs shared by every per-account client.
func (m *Manager) Endpoints() Endpoints {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.endpoints
}

// ActiveDesktopProfile resolves the desktop client profile in force for every
// account. The version is a global setting, so all clients share one profile.
func (m *Manager) ActiveDesktopProfile() desktopcompat.Profile {
	if m == nil || m.cfg == nil {
		return desktopcompat.DefaultProfile()
	}
	return desktopcompat.ResolveOrDefault(m.cfg.Get().DesktopVersion)
}

// InvalidateSciXCatalogCaches drops every cached SciX model catalog. A version
// switch can change the catalog tag, and a catalog keyed by the previous tag must
// never be served under the new one.
func (m *Manager) InvalidateSciXCatalogCaches() {
	if m == nil {
		return
	}
	if m.sharedCatalog != nil {
		m.sharedCatalog.Clear()
	}
	m.mu.RLock()
	clients := make([]*Client, 0, len(m.clients))
	for _, cli := range m.clients {
		clients = append(clients, cli)
	}
	m.mu.RUnlock()
	for _, cli := range clients {
		cli.clearCatalogCache()
	}
}

// ForAccount returns the cached per-account Client bound to accountID.
// The device profile is read once, when the client is created; afterwards the
// cached client is returned directly, so the gateway's per-request path costs no
// database query. An operator edit calls InvalidateAccountClient, which makes the
// next request rebuild this account's client — and only this one.
func (m *Manager) ForAccount(accountID string) *Client {
	id := strings.TrimSpace(accountID)

	m.mu.RLock()
	if cli, ok := m.clients[id]; ok {
		m.mu.RUnlock()
		return cli
	}
	ep := m.endpoints
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if cli, ok := m.clients[id]; ok {
		return cli
	}
	profile := m.deviceProfileFor(id)
	scope := m.store.ForAccount(id)
	cli := NewClient(m.http.WithProfile(profile), m.cfg, scope)
	cli.device = profile
	cli.sharedCatalog = m.sharedCatalog
	cli.SetEndpoints(ep)
	m.clients[id] = cli
	return cli
}

// InvalidateAccountClient drops a cached client so the next request rebuilds it.
// An operator edit to an account's device profile must call this; no other path
// needs to, because nothing else changes a profile after creation.
func (m *Manager) InvalidateAccountClient(accountID string) {
	if m == nil {
		return
	}
	id := strings.TrimSpace(accountID)
	if id == "" {
		return
	}
	m.mu.Lock()
	delete(m.clients, id)
	m.mu.Unlock()
}

// deviceProfileFor reads an account's persisted fingerprint without failing the
// request path: an unknown or unreadable profile falls back to the legacy default
// that pre-upgrade accounts were already using.
func (m *Manager) deviceProfileFor(accountID string) deviceprofile.Profile {
	if m == nil || m.store == nil || accountID == "" {
		return deviceprofile.Default()
	}
	if p, ok, err := m.store.DeviceProfileForAccount(accountID); err == nil && ok {
		return p.Normalize()
	}
	return deviceprofile.LegacyDefault(m.http.UserAgent())
}

// ForLogin returns a short-lived Client and LoginScope used when adding or re-authenticating a Bohrium account.
// Newly authenticated accounts are persisted with PoolEnabled=false by default.
func (m *Manager) ForLogin(label string) (*Client, *store.LoginScope) {
	return m.ForLoginWithProfile(label, deviceprofile.Profile{})
}

// ForLoginWithProfile is ForLogin with a device profile the caller has already
// reserved. A WeChat QR flow uses it so every poll of one QR code, and the phone
// binding that follows, all describe the same device.
func (m *Manager) ForLoginWithProfile(label string, candidate deviceprofile.Profile) (*Client, *store.LoginScope) {
	m.mu.RLock()
	ep := m.endpoints
	m.mu.RUnlock()

	scope := m.store.ForLoginWithProfile(label, candidate)
	profile := candidate.Normalize()
	if profile.IsZero() {
		if p, ok, err := scope.DeviceProfile(); err == nil && ok {
			profile = p
		}
	}
	cli := NewClient(m.http.WithProfile(profile), m.cfg, scope)
	cli.device = profile
	cli.SetEndpoints(ep)
	return cli, scope
}

// Ephemeral returns a client suitable for pre-authentication operations (WeChat QR, OAuth URL, OTP send, PDF count).
// It presents the legacy default device, because no account exists yet to supply
// one; a QR flow that has already reserved a profile uses EphemeralWithProfile.
func (m *Manager) Ephemeral() *Client {
	return m.EphemeralWithProfile(deviceprofile.Profile{})
}

// EphemeralWithProfile is Ephemeral with an explicit device profile, so a QR flow
// can present the same device it will later assign to the new account.
func (m *Manager) EphemeralWithProfile(profile deviceprofile.Profile) *Client {
	m.mu.RLock()
	ep := m.endpoints
	m.mu.RUnlock()
	chosen := profile.Normalize()
	if chosen.IsZero() {
		chosen = deviceprofile.LegacyDefault(m.http.UserAgent())
	}
	cli := NewClient(m.http.WithProfile(chosen), m.cfg, m.store)
	cli.device = chosen
	cli.SetEndpoints(ep)
	return cli
}

// DeleteAccount evicts any cached client and permanently removes the account (and its bindings) from SQLite.
func (m *Manager) DeleteAccount(accountID string) error {
	id := strings.TrimSpace(accountID)
	m.mu.Lock()
	delete(m.clients, id)
	m.mu.Unlock()
	return m.store.DeleteAccount(id)
}

// RefreshAccountBalance queries live Bohrium photon/org/wallet balances for accountID and persists the snapshot.
// If the stored account has no nickname yet, it also performs a best-effort profile backfill.
//
// Concurrent callers for the same account share a single upstream query, so a
// manual query and a settlement-driven one never race to overwrite each other's
// snapshot. Callers still honour their own context: waiting for a shared call is
// abandoned when the caller goes away, while the shared call keeps running for
// whoever is still waiting.
func (m *Manager) RefreshAccountBalance(ctx context.Context, accountID string) (*PointsAndCapacity, error) {
	id := strings.TrimSpace(accountID)
	if id == "" {
		return nil, ErrBohriumNotLoggedIn
	}

	m.refreshMu.Lock()
	if call, ok := m.refreshing[id]; ok {
		m.refreshMu.Unlock()
		select {
		case <-call.done:
			return call.assets, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &balanceRefreshCall{done: make(chan struct{})}
	m.refreshing[id] = call
	m.refreshMu.Unlock()

	defer func() {
		m.refreshMu.Lock()
		delete(m.refreshing, id)
		m.refreshMu.Unlock()
		close(call.done)
	}()

	cli := m.ForAccount(id)
	assets, err := cli.GetPointsAndCapacity(ctx)
	if err != nil {
		call.err = err
		return nil, err
	}
	// A failed snapshot write must surface: the caller would otherwise report a
	// balance it never actually stored, and the local estimate would keep
	// subtracting from a baseline that was never refreshed.
	if err := m.store.UpdateAccountBalance(id, assets.PhotonBalance, assets.OrgBalance, assets.WalletBalance); err != nil {
		call.err = err
		return nil, err
	}
	if acc, ok, _ := m.store.GetAccount(id); ok && acc != nil && strings.TrimSpace(acc.Nickname) == "" {
		_, _, _ = cli.SyncProfile(ctx)
	}
	call.assets = assets
	return assets, nil
}

// SyncMissingProfiles backfills missing Bohrium nicknames/profiles for existing accounts in SQLite.
func (m *Manager) SyncMissingProfiles(ctx context.Context) int {
	accounts, err := m.store.ListAccounts()
	if err != nil {
		return 0
	}
	now := time.Now().UTC()
	updated := 0
	for _, acc := range accounts {
		if ctx.Err() != nil {
			return updated
		}
		if strings.TrimSpace(acc.Token) == "" || strings.TrimSpace(acc.Nickname) != "" {
			continue
		}
		if !acc.ExpiresAt.IsZero() && !acc.ExpiresAt.After(now) {
			continue
		}
		subCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if _, changed, err := m.ForAccount(acc.ID).SyncProfile(subCtx); err == nil && changed {
			updated++
		}
		cancel()
	}
	return updated
}

// WarmSciXCatalog eagerly populates the per-account and shared SciX model catalog cache
// using the first healthy authenticated account (preferring pooled accounts).
func (m *Manager) WarmSciXCatalog(ctx context.Context) error {
	accounts, err := m.store.ListPoolAccounts()
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		accounts, err = m.store.ListAccounts()
		if err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	var lastErr error
	for _, acc := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.TrimSpace(acc.Token) == "" {
			continue
		}
		if !acc.ExpiresAt.IsZero() && !acc.ExpiresAt.After(now) {
			continue
		}
		if _, cErr := m.ForAccount(acc.ID).GetSciXModelCatalog(ctx, false); cErr == nil {
			return nil
		} else {
			lastErr = cErr
		}
	}
	return lastErr
}
