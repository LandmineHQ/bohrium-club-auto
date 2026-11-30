package openai

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
)

const (
	maxRequestBodyBytes       = 32 * 1024 * 1024 // 32 MiB to accommodate multimodal base64 images
	maxFailoverAttempts       = 3
	statusClientClosedRequest = 499 // Nginx / OpenResty convention for caller/CDN disconnects
)

type ctxKey string

const (
	ctxKeyExplicitAccount ctxKey = "bohrium_explicit_account_id"
	ctxKeyAPIKeyID        ctxKey = "bohrium_api_key_id"
	ctxKeyAPIKeyName      ctxKey = "bohrium_api_key_name"
)

// WithExplicitAccountID attaches an internal-only account override (used by Admin Playground).
// External /v1/* callers cannot set this context value and always use the weighted OpenAI routing pool.
func WithExplicitAccountID(ctx context.Context, accountID string) context.Context {
	return context.WithValue(ctx, ctxKeyExplicitAccount, strings.TrimSpace(accountID))
}

// WithCallerKeyIdentity overrides the API key identity recorded in analytics (used by Admin Playground).
func WithCallerKeyIdentity(ctx context.Context, keyID, keyName string) context.Context {
	ctx = context.WithValue(ctx, ctxKeyAPIKeyID, strings.TrimSpace(keyID))
	return context.WithValue(ctx, ctxKeyAPIKeyName, strings.TrimSpace(keyName))
}

func explicitAccountFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyExplicitAccount).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func apiKeyScopeFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyAPIKeyID).(string); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return "default"
}

func apiKeyIdentityFromCtx(ctx context.Context) (string, string) {
	id := apiKeyScopeFromCtx(ctx)
	name := ""
	if v, ok := ctx.Value(ctxKeyAPIKeyName).(string); ok {
		name = strings.TrimSpace(v)
	}
	if name == "" {
		name = id
	}
	return id, name
}

// Gateway exposes full OpenAI-compatible /v1/models, /v1/user/balance, /v1/chat/completions, and /v1/responses endpoints
// backed by a multi-account weighted-balance routing pool over Bohrium desktop client's native Sigma LLM protocol.
type Gateway struct {
	cfg                          *config.Manager
	mgr                          *bohrium.Manager
	router                       *PoolRouter
	respDir                      *ResponseStore
	keyLimiter                   *keyRateLimiter
	photon                       *photonTracker
	keepaliveNanos               atomic.Int64
	preHeaderKeepaliveDelayNanos atomic.Int64
}

// NewGateway constructs a multi-account OpenAI-compatible Bohrium gateway.
func NewGateway(cfg *config.Manager, mgr *bohrium.Manager) *Gateway {
	gw := &Gateway{
		cfg:        cfg,
		mgr:        mgr,
		router:     NewPoolRouter(mgr),
		respDir:    OpenResponseStore(mgr.Store()),
		keyLimiter: newKeyRateLimiter(),
		photon:     newPhotonTracker(mgr, cfg),
	}
	gw.respDir.onRecorded = gw.photon.Track
	gw.photon.ResumePending()
	gw.keepaliveNanos.Store(int64(defaultKeepaliveInterval))
	gw.preHeaderKeepaliveDelayNanos.Store(int64(defaultPreHeaderKeepaliveDelay))
	return gw
}

// Close stops background billing, mirroring and trace work before the store closes.
func (g *Gateway) Close() {
	if g != nil {
		g.photon.Stop()
	}
}

// SetKeepaliveInterval overrides the periodic SSE / non-stream keepalive interval (used in tests).
func (g *Gateway) SetKeepaliveInterval(d time.Duration) {
	g.keepaliveNanos.Store(int64(d))
}

func (g *Gateway) keepaliveInterval() time.Duration {
	return time.Duration(g.keepaliveNanos.Load())
}

// SetPreHeaderKeepaliveDelay overrides the delay before emitting pre-header keepalive (used in tests).
func (g *Gateway) SetPreHeaderKeepaliveDelay(d time.Duration) {
	g.preHeaderKeepaliveDelayNanos.Store(int64(d))
}

func (g *Gateway) preHeaderKeepaliveDelay() time.Duration {
	return time.Duration(g.preHeaderKeepaliveDelayNanos.Load())
}

func classifyStreamErrorStatus(ctx context.Context) int {
	if ctx != nil && ctx.Err() != nil {
		return statusClientClosedRequest
	}
	return http.StatusBadGateway
}

// Router returns the underlying multi-account PoolRouter.
func (g *Gateway) Router() *PoolRouter {
	return g.router
}

// V1Router returns a chi.Router mounted at /v1 with CORS, API key authentication, quota, and rate-limit middleware.
func (g *Gateway) V1Router() chi.Router {
	r := chi.NewRouter()
	r.Use(g.corsMiddleware)

	r.Group(func(r chi.Router) {
		r.Use(g.authAndPolicyMiddleware)
		routeGet(r, "/models", g.handleListModels)
		routeGet(r, "/models/*", g.handleGetModel)
		routeGet(r, "/user/balance", g.handleGetUserBalance)
		r.Post("/chat/completions", g.handleChatCompletions)
		r.Post("/responses", g.handleCreateResponse)
		r.Post("/images/generations", g.handleImageGenerations)
		r.Post("/search", g.handleSearch)
		routeGet(r, "/responses/{id}/input_items", g.handleGetResponseInputItems)
		routeGet(r, "/responses/{id}", g.handleGetResponse)
		r.Delete("/responses/{id}", g.handleDeleteResponse)
	})
	return r
}

// Handler returns an http.Handler serving all /v1/* endpoints.
func (g *Gateway) Handler() http.Handler {
	r := chi.NewRouter()
	r.Mount("/v1", g.V1Router())
	return r
}

// RegisterRoutes mounts all OpenAI /v1/* endpoints onto a standard http.ServeMux.
func (g *Gateway) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("/v1/", g.Handler())
}

// Stats returns live gateway request & token telemetry for the Web Console.
func (g *Gateway) Stats() StatsSnapshot {
	return g.respDir.Stats()
}

func (g *Gateway) applyCORS(w http.ResponseWriter) {
	origins := "*"
	if g.cfg != nil {
		if v := strings.TrimSpace(g.cfg.Get().Gateway.CORSOrigins); v != "" {
			origins = v
		}
	}
	w.Header().Set("Access-Control-Allow-Origin", origins)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, x-api-key, api-key, OpenAI-Beta, x-scix-execution, x-session-id, traceparent, X-Refresh-Models")
	w.Header().Set("Access-Control-Expose-Headers", "x-request-id, openai-request-id, x-bohrium-routing-mode, x-service-call-id, retry-after")
}

func (g *Gateway) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.applyCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (g *Gateway) authAndPolicyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwCfg := g.cfg.Get().Gateway
		if !gwCfg.Enabled {
			WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "gateway_disabled", "OpenAI gateway is disabled in configuration")
			return
		}

		keyID, keyName := "", ""
		if existingID, ok := r.Context().Value(ctxKeyAPIKeyID).(string); ok && strings.TrimSpace(existingID) != "" {
			keyID, keyName = apiKeyIdentityFromCtx(r.Context())
		}
		var (
			callerKey    config.APIKey
			hasKeyPolicy bool
		)
		if keyID == "" {
			candidate := extractAPIKey(r)
			matched, authErr := authenticateAPIKey(candidate, gwCfg.APIKeys, time.Now().UTC())
			if authErr != nil {
				WriteError(w, http.StatusUnauthorized, "authentication_error", authErr.code, authErr.message)
				return
			}
			if matched.ID != "" {
				callerKey = matched
				hasKeyPolicy = true
				keyID, keyName = matched.ID, strings.TrimSpace(matched.Name)
				if keyName == "" {
					keyName = matched.ID
				}
			} else if !gwCfg.AllowNoAuth {
				WriteError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Invalid or missing API key; provide Authorization: Bearer <sk-brm-...>")
				return
			} else {
				keyID, keyName = "public", "无鉴权访问 (Public)"
			}
		}

		ctx := WithCallerKeyIdentity(r.Context(), keyID, keyName)
		if hasKeyPolicy {
			ctx = withCallerKeyPolicy(ctx, callerKey)
			if !g.enforceKeyQuota(w, r, callerKey) {
				return
			}
			decision := g.keyLimiter.acquire(callerKey.ID, callerKey.RateLimit, callerKey.ConcurrencyLimit, time.Now())
			if !decision.allowed {
				if decision.retryAfter > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(decision.retryAfter))
				}
				WriteError(w, http.StatusTooManyRequests, "rate_limit_error", decision.code, decision.message)
				return
			}
			defer decision.release()
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func routeGet(r chi.Router, pattern string, h http.HandlerFunc) {
	r.Get(pattern, h)
	r.Head(pattern, h)
}

func pathParam(r *http.Request, key string) string {
	if v := chi.URLParam(r, key); v != "" {
		return strings.TrimSpace(unescapeChiParam(r, v))
	}
	return strings.TrimSpace(r.PathValue(key))
}

func wildcardParam(r *http.Request, fallbackKey string) string {
	if v := chi.URLParam(r, "*"); v != "" {
		return strings.TrimSpace(unescapeChiParam(r, v))
	}
	return strings.TrimSpace(r.PathValue(fallbackKey))
}

func unescapeChiParam(r *http.Request, v string) string {
	if r.URL != nil && r.URL.RawPath != "" {
		if decoded, err := url.PathUnescape(v); err == nil {
			return decoded
		}
	}
	return v
}

func extractAPIKey(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		return auth
	}
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		return k
	}
	if k := strings.TrimSpace(r.Header.Get("api-key")); k != "" {
		return k
	}
	return ""
}
