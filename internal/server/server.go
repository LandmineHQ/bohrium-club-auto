package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/openai"
	"bohrium-club-auto/internal/scheduler"
	"bohrium-club-auto/internal/store"
	"bohrium-club-auto/web"
)

// Server exposes the admin-protected Multi-Account Web Console, REST API, and OpenAI /v1/* gateway.
type Server struct {
	version        string
	cfg            *config.Manager
	store          *store.Store
	httpCli        *chromehttp.Client
	mgr            *bohrium.Manager
	scheduler      *scheduler.Scheduler
	gateway        *openai.Gateway
	limiter        *loginRateLimiter
	router         chi.Router
	startedAt      time.Time
	weChatBindings weChatBindingSessions
	weChatScenes   weChatScenes

	// chromeCatalogURL is the Chrome for Testing index the console's UA picker is
	// built from. Production uses the official URL; tests point it at a local
	// stub so no unit test reaches the public internet.
	chromeCatalogURL string
	catalogCache     chromeCatalogCache
}

// New builds the HTTP server and registers all routes.
func New(version string, cfg *config.Manager, st *store.Store, httpCli *chromehttp.Client, mgr *bohrium.Manager, sched *scheduler.Scheduler) *Server {
	s := &Server{
		version:   version,
		cfg:       cfg,
		store:     st,
		httpCli:   httpCli,
		mgr:       mgr,
		scheduler: sched,
		gateway:   openai.NewGateway(cfg, mgr),
		limiter:   newLoginRateLimiter(),
		router:    chi.NewRouter(),
		startedAt: time.Now().UTC(),

		chromeCatalogURL: deviceprofile.OfficialCatalogURL,
	}
	s.routes()
	return s
}

// Gateway returns the embedded OpenAI-compatible gateway handler.
func (s *Server) Gateway() *openai.Gateway {
	return s.gateway
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.router
}

func (s *Server) routes() {
	r := s.router

	// Public health check & admin auth endpoints
	routeGet(r, "/healthz", s.handleHealthz)
	r.Route("/api/auth", func(r chi.Router) {
		routeGet(r, "/status", s.handleAuthStatus)
		r.Post("/login", s.handleAuthLogin)
		r.Post("/logout", s.handleAuthLogout)
	})

	// Admin-protected /api/* operational endpoints
	r.Route("/api", func(r chi.Router) {
		r.Use(s.requireAdminMiddleware)

		routeGet(r, "/overview", s.handleOverview)
		routeGet(r, "/assets", s.handleGetAssets)
		routeGet(r, "/logs", s.handleGetLogs)
		routeGet(r, "/settings", s.handleGetSettings)
		r.Put("/settings", s.handleUpdateSettings)
		routeGet(r, "/prompts/catalog", s.handlePromptCatalog)
		routeGet(r, "/device-profile/chrome-versions", s.handleChromeVersionCatalog)

		r.Route("/accounts", func(r chi.Router) {
			routeGet(r, "/", s.handleListAccounts)
			r.Post("/run-all", s.handleRunAllAccounts)
			// Static batch/transfer paths are registered before /{id} so chi never treats them as IDs.
			r.Post("/export", s.handleExportAccounts)
			r.Post("/import/preview", s.handlePreviewAccountImport)
			r.Post("/import", s.handleImportAccounts)
			r.Post("/batch/delete", s.handleBatchDeleteAccounts)
			r.Post("/batch/refresh-token", s.handleBatchRefreshTokens)
			r.Post("/batch/checkin", s.handleBatchCheckinAccounts)
			r.Route("/{id}", func(r chi.Router) {
				routeGet(r, "/detail", s.handleAccountDetail)
				r.Patch("/", s.handleUpdateAccount)
				r.Delete("/", s.handleDeleteAccount)
				r.Put("/device-profile", s.handleAccountUpdateDeviceProfile)
				r.Post("/device-profile/randomize", s.handleAccountRandomizeDeviceProfile)
				r.Post("/refresh-token", s.handleAccountRefreshToken)
				r.Post("/refresh-balance", s.handleAccountRefreshBalance)
				r.Post("/tasks/claim-all", s.handleAccountClaimAll)
				r.Post("/tasks/claim", s.handleAccountClaimOne)
				r.Post("/tasks/run", s.handleAccountRunOne)
				r.Post("/tasks/run-all", s.handleAccountRunAll)
				routeGet(r, "/benefits/client-login", s.handleAccountClientLoginBenefitStatus)
			})
		})

		// Bohrium login endpoints (new accounts default to PoolEnabled=false)
		r.Route("/bohrium", func(r chi.Router) {
			routeGet(r, "/session", s.handleBohriumSession)
			r.Post("/wechat/qr", s.handleWeChatQR)
			routeGet(r, "/wechat/poll", s.handleWeChatPoll)
			r.Post("/wechat/binding/code", s.handleWeChatBindingCode)
			r.Post("/wechat/binding/complete", s.handleWeChatBindingComplete)
			r.Post("/oauth/url", s.handleOAuthURL)
			r.Post("/oauth/verify", s.handleOAuthVerify)
			r.Post("/captcha/prepare", s.handlePrepareCaptcha)
			r.Post("/code/send", s.handleSendCode)
			r.Post("/login/code", s.handleCodeLogin)
			r.Post("/login/token", s.handleImportToken)
			r.Post("/login/password", s.handlePasswordLogin)
			r.Post("/refresh-token", s.handleAccountRefreshToken)
			r.Post("/logout", s.handleBohriumLogout)
		})

		// Backward-compatible task endpoints
		r.Route("/tasks", func(r chi.Router) {
			routeGet(r, "/", s.handleGetTasks)
			routeGet(r, "/jobs", s.handleListTaskJobs)
			routeGet(r, "/jobs/{id}", s.handleGetTaskJob)
			r.Post("/claim-all", s.handleAccountClaimAll)
			r.Post("/claim", s.handleAccountClaimOne)
			r.Post("/run", s.handleAccountRunOne)
			r.Post("/run-all", s.handleAccountRunAll)
		})

		r.Route("/recon", func(r chi.Router) {
			routeGet(r, "/status", s.handleReconStatus)
			r.Post("/pull", s.handleReconPull)
			r.Post("/diff", s.handleReconDiff)
		})

		// Desktop client compatibility: which verified profile is active, and a
		// read-only probe for a newer upstream build.
		r.Route("/desktop", func(r chi.Router) {
			routeGet(r, "/version", s.handleGetDesktopVersion)
			r.Post("/check-update", s.handleCheckDesktopUpdate)
		})

		// Admin OpenAI Gateway, Routing Pool, Analytics & 7-Day Session Binding endpoints
		r.Route("/gateway", func(r chi.Router) {
			routeGet(r, "/status", s.handleGatewayStatus)
			routeGet(r, "/analytics", s.handleGatewayAnalytics)
			routeGet(r, "/analytics/logs", s.handleGatewayAnalyticsLogs)
			routeGet(r, "/analytics/error/{requestId}", s.handleGatewayErrorEvent)
			r.Post("/analytics/purge", s.handleGatewayPurgeAnalytics)
			r.Put("/pool", s.handleGatewaySetPool)
			routeGet(r, "/bindings", s.handleGatewayListBindings)
			r.Delete("/bindings/{hash}", s.handleGatewayDeleteBinding)
			r.Delete("/bindings", s.handleGatewayClearBindings)
			r.Post("/models/refresh", s.handleGatewayRefreshModels)
			r.Patch("/models/*", s.handleGatewayUpdateModel)
			routeGet(r, "/keys", s.handleGatewayListKeys)
			r.Post("/keys", s.handleGatewayCreateKey)
			r.Patch("/keys/{id}", s.handleGatewayUpdateKey)
			r.Post("/keys/{id}/regenerate", s.handleGatewayRegenerateKey)
			r.Delete("/keys/{id}", s.handleGatewayDeleteKey)
			r.Put("/settings", s.handleGatewayUpdateSettings)
			r.Post("/preflight", s.handleGatewayPreflight)
			r.Post("/playground", s.handleGatewayPlayground)
		})
	})

	// OpenAI-compatible /v1/* endpoints (authenticated via Gateway API key)
	r.Mount("/v1", s.gateway.V1Router())

	// Embedded Vite/React Web Dashboard SPA (web/dist)
	spa := spaHandler(web.FS)
	routeGet(r, "/*", spa.ServeHTTP)
}

func (s *Server) isAdminAuthenticated(r *http.Request) bool {
	cfg := s.cfg.Get()
	if hdr := strings.TrimSpace(r.Header.Get("X-Admin-Password")); hdr != "" {
		return verifyPasswordConstantTime(hdr, cfg.AdminPassword)
	}
	c, err := r.Cookie(adminCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	return verifyAdminSession(c.Value, cfg.SessionSecret, cfg.AdminPassword)
}

func (s *Server) requireAdminMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdminAuthenticated(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"ok":    false,
				"error": "需要管理员密码登录",
			})
			return
		}
		next.ServeHTTP(w, r)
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

type badInputError struct{ msg string }

func (e *badInputError) Error() string { return e.msg }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
