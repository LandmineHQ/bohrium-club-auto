package openai

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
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
	ctxKeyExposeDebug     ctxKey = "bohrium_expose_error_debug"
)

// WithExposeDebug lets the admin console receive internal error diagnostics.
// External callers never get this context value.
func WithExposeDebug(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyExposeDebug, true)
}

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

// SetServiceRunTimings overrides the standalone service bucket idle debounce and
// hard lifetime cap (used in tests).
func (g *Gateway) SetServiceRunTimings(idleTTL, maxAge time.Duration) {
	if g != nil && g.photon != nil {
		g.photon.setServiceRunTimings(idleTTL, maxAge)
	}
}

// Router returns the underlying multi-account PoolRouter.
func (g *Gateway) Router() *PoolRouter {
	return g.router
}

// recoveryMiddleware turns a handler panic into a recorded 500 instead of a
// dropped connection with no usage row.
func (g *Gateway) recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			sc := scopeFrom(r.Context())
			reqID := ""
			if sc != nil {
				reqID = sc.id
			}
			slog.Error("gateway handler panic",
				"req_id", reqID,
				"endpoint", r.URL.Path,
				"panic", fmt.Sprint(rec),
				"stack", string(debug.Stack()),
			)
			g.fail(w, r.Context(), newGatewayError("internal_error").WithDetail(fmt.Sprint(rec)).Uncounted(), failOptions{})
		}()
		next.ServeHTTP(w, r)
	})
}

// V1Router returns a chi.Router mounted at /v1 with CORS, API key authentication, quota, and rate-limit middleware.
func (g *Gateway) V1Router() chi.Router {
	r := chi.NewRouter()
	r.Use(g.corsMiddleware)
	r.Use(g.requestScopeMiddleware)
	r.Use(g.recoveryMiddleware)

	r.Group(func(r chi.Router) {
		r.Use(g.authAndPolicyMiddleware)
		routeGet(r, "/models", g.handleListModels)
		routeGet(r, "/models/*", g.handleGetModel)
		routeGet(r, "/user/balance", g.handleGetUserBalance)
		r.Post("/chat/completions", g.handleChatCompletions)
		r.Post("/responses", g.handleCreateResponse)
		r.Post("/images/generations", g.handleImageGenerations)
		r.Post("/images/edits", g.handleImageEdits)
		r.Post("/tools/search", g.handleDeepSeekSearch)
		r.Post("/tools/fetch", g.handleDeepSeekFetch)
		routeGet(r, "/responses/{id}/input_items", g.handleGetResponseInputItems)
		routeGet(r, "/responses/{id}", g.handleGetResponse)
		r.Delete("/responses/{id}", g.handleDeleteResponse)
	})

	// Unknown paths and verbs inside /v1 still answer with a provenance-tagged
	// OpenAI envelope instead of chi's bare text 404/405.
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		g.fail(w, req.Context(), newGatewayError("unsupported_endpoint").Uncounted(), failOptions{})
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, req *http.Request) {
		g.fail(w, req.Context(), newGatewayError("method_not_allowed").Uncounted(), failOptions{})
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
	w.Header().Set("Access-Control-Expose-Headers", "x-request-id, openai-request-id, x-upstream-request-id, x-bohrium-routing-mode, x-bohrium-error-origin, x-bohrium-error-stage, x-bohrium-error-code, x-service-call-id, retry-after")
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
		sc := scopeFrom(r.Context())
		gwCfg := g.cfg.Get().Gateway
		if !gwCfg.Enabled {
			g.fail(w, r.Context(), newGatewayError("gateway_disabled").Uncounted(), failOptions{})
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
				g.fail(w, r.Context(), newGatewayError(authErr.code).WithMessage(authErr.message).WithDetail(authErr.message).Uncounted(), failOptions{})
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
				g.fail(w, r.Context(), newGatewayError("invalid_api_key").Uncounted(), failOptions{})
				return
			} else {
				keyID, keyName = "public", "无鉴权访问 (Public)"
			}
		}
		if sc != nil {
			sc.setKeyIdentity(keyID, keyName)
		}

		ctx := WithCallerKeyIdentity(r.Context(), keyID, keyName)
		if hasKeyPolicy {
			ctx = withCallerKeyPolicy(ctx, callerKey)
			if !g.enforceKeyQuota(w, r.WithContext(ctx), callerKey) {
				return
			}
			decision := g.keyLimiter.acquire(callerKey.ID, callerKey.RateLimit, callerKey.ConcurrencyLimit, time.Now())
			if !decision.allowed {
				if decision.retryAfter > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(decision.retryAfter))
				}
				g.fail(w, ctx, newGatewayError(decision.code).WithMessage(decision.message).WithDetail(decision.message).Uncounted(), failOptions{})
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
