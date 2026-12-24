package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"cmdcode2api/internal/i18n"
	"cmdcode2api/internal/web"
)

var serverStartedAt = time.Now()

// ctxKey identifies private context keys in request contexts.
type ctxKey int

const (
	ctxKeyClientKeyID ctxKey = iota
	ctxKeyCmdZdr
	ctxKeySessionID
)

// clientKeyID returns the authenticated client key ID stored by
// authMiddleware, or "".
func clientKeyIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(ctxKeyClientKeyID).(string)
	return id
}

// withCmdZdr returns a context with the X-Cmd-Zdr header value attached.
func withCmdZdr(ctx context.Context, val string) context.Context {
	return context.WithValue(ctx, ctxKeyCmdZdr, val)
}

// cmdZdrFrom returns the X-Cmd-Zdr header value stored in ctx, or "".
func cmdZdrFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	val, _ := ctx.Value(ctxKeyCmdZdr).(string)
	return val
}

// withSessionID returns a context with the client's X-Session-Id header value attached.
func withSessionID(ctx context.Context, val string) context.Context {
	return context.WithValue(ctx, ctxKeySessionID, val)
}

// sessionIDFrom returns the X-Session-Id header value stored in ctx, or "".
func sessionIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	val, _ := ctx.Value(ctxKeySessionID).(string)
	return val
}

func authMiddleware(cfg *Config, keys *ClientKeyPool) func(http.Handler) http.Handler {
	if keys == nil {
		// Legacy single-key setup (also keeps direct middleware use in tests
		// working without a pool).
		if cfg.APIKey != "" {
			keys = NewClientKeyPool([]ClientKeyConfig{{Name: "default", Key: cfg.APIKey}})
		} else {
			keys = NewClientKeyPool(nil)
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// /health, /usage, the /webui pages and CORS preflight need no Bearer auth;
			// /admin/* has its own admin-password auth.
			if r.Method == http.MethodOptions || isPublicPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			presented := clientCredentials(r)
			if len(presented) == 0 {
				writeAuthError(w, r, "missing Authorization header")
				return
			}
			var ck *ClientKey
			for _, key := range presented {
				if found := keys.Lookup(key); found != nil && found.Enabled {
					ck = found
					break
				}
			}
			if ck == nil {
				writeAuthError(w, r, "invalid API key")
				return
			}
			ck.RecordUsed()
			ctx := context.WithValue(r.Context(), ctxKeyClientKeyID, ck.ID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// clientCredentials lists the keys a request presents. Anthropic clients use
// x-api-key, and may send an unrelated Authorization token beside it, so both
// are candidates.
func clientCredentials(r *http.Request) []string {
	var out []string
	if key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		out = append(out, key)
	}
	if key := r.Header.Get("X-Api-Key"); key != "" {
		out = append(out, key)
	}
	return out
}

// writeAuthError answers in the error shape of the API being called.
func writeAuthError(w http.ResponseWriter, r *http.Request, msg string) {
	if r.URL.Path == anthropicMessagesPath {
		writeAnthropicError(w, http.StatusUnauthorized, msg)
		return
	}
	writeError(w, http.StatusUnauthorized, "authentication_error", msg)
}

func isPublicPath(path string) bool {
	switch path {
	case "/health", "/usage", "/webui", "/webui/":
		return true
	}
	switch {
	case strings.HasPrefix(path, "/webui/"):
		return true
	case strings.HasPrefix(path, "/admin/"):
		return true
	}
	return false
}

// adminAuth guards the admin API with the separate admin_password. Failed
// attempts are rate limited per source IP; the limiter instance lives as
// long as the middleware does (pass nil to get a fresh one).
func adminAuth(cfg *Config, limiter *ipRateLimiter) func(http.Handler) http.Handler {
	if limiter == nil {
		limiter = newIPRateLimiter()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := requestClientIP(r)
			if ok, retryAfter := limiter.Allow(ip); !ok {
				seconds := int(retryAfter.Seconds()) + 1
				w.Header().Set("Retry-After", strconv.Itoa(seconds))
				writeAdminError(w, r, http.StatusTooManyRequests,
					i18n.Message(i18n.FromRequest(r), "too many failed attempts, retry in %d seconds", seconds))
				return
			}
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "Bearer ") {
				limiter.Fail(ip)
				writeAdminError(w, r, 401, "missing Authorization header")
				return
			}
			key := strings.TrimPrefix(auth, "Bearer ")
			if !subtleConstantTimeEqual(key, cfg.adminPassword()) {
				limiter.Fail(ip)
				writeAdminError(w, r, 401, "invalid admin password")
				return
			}
			limiter.Reset(ip)
			next.ServeHTTP(w, r)
		})
	}
}

// securityHeaders adds hardening headers to every response. The CSP allows
// the embedded console's inline script/styles while blocking framing,
// sniffing, referrer leakage, and external content sources.
func securityHeaders() func(http.Handler) http.Handler {
	csp := "default-src 'self'; " +
		"script-src 'self' 'unsafe-inline'; " +
		"style-src 'unsafe-inline'; " +
		"connect-src 'self'; " +
		"img-src 'self' data:; " +
		"base-uri 'none'; form-action 'self'; frame-ancestors 'none'; object-src 'none'"
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("Content-Security-Policy", csp)
			next.ServeHTTP(w, r)
		})
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Cmd-Zdr, X-Session-Id, X-Api-Key, Anthropic-Version, Anthropic-Beta, Anthropic-Dangerous-Direct-Browser-Access")
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorder, wrapped := newStatusRecorder(w)
		next.ServeHTTP(wrapped, r)
		if r.URL.Path != "/health" {
			log.Print(formatHTTPLog(r.Method, r.URL.Path, recorder.status, time.Since(start), requestClientIP(r)))
		}
	})
}

func runServer(cc *CCClient, cfg *Config, usage *UsageTracker, ring *logRing) error {
	serverStartedAt = time.Now()

	pool := cc.Pool
	if pool == nil {
		pool = NewAccountPool(nil)
	}
	keys := NewClientKeyPool(cfg.APIKeys)
	quotas := NewQuotaService(cc, pool, usage)
	cc.Quota = quotas
	// Honor persisted credit floors before the first request can be routed.
	quotas.ApplyCached()

	mux := http.NewServeMux()

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	kiro := NewKiroProvider(kiroConfigWithEnv(cfg.Kiro, os.Getenv))
	logKiroStartup(kiro)
	kiro.Start()
	defer kiro.Close()
	mux.HandleFunc("/v1/chat/completions", kiroDispatch(kiro, cfg, usage, handleChatCompletions(cc, cfg, usage)))
	mux.HandleFunc("POST "+anthropicMessagesPath, handleAnthropicMessages(cc, kiro, cfg, usage))
	mux.HandleFunc("/v1/models", handleModelsWithPool(cfg, pool, quotas, kiro.ModelInfos()...))
	mux.HandleFunc("POST /v1/web-search", handleWebSearch(cc))
	mux.HandleFunc("POST /v1/web-fetch", handleWebFetch(cc))
	mux.HandleFunc("/usage", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(usage.Snapshot())
	})

	// WebUI: the admin API and the embedded single-file interface are mounted under /webui, leaving the root path for the API.
	adminMux := http.NewServeMux()
	registerAdminRoutes(adminMux, cc, pool, keys, cfg, usage, ring, quotas, kiro)
	if cfg.WebUIEnabled() {
		mux.Handle("/admin/", adminAuth(cfg, nil)(adminMux))
		// Public endpoint where the Command Code page posts the credential back
		// (guarded by the state check, not the admin password). Registered as a
		// more specific pattern to bypass adminAuth.
		mux.HandleFunc("POST /admin/api/oauth/callback", handleWebOAuthCallback())
		mux.HandleFunc("/webui", web.Handler())
		mux.HandleFunc("/webui/", web.Handler())
	}

	var handler http.Handler = mux
	handler = authMiddleware(cfg, keys)(handler)
	handler = securityHeaders()(handler)
	handler = loggingMiddleware(handler)
	handler = corsMiddleware(handler)

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	srv := &http.Server{
		Addr:         addr,
		Handler:      handler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 600 * time.Second, // streaming responses need a long timeout
		IdleTimeout:  120 * time.Second,
	}

	shutdownSignal, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	// Quota collection: refresh once right after startup, then every 5 minutes; stop when the service exits.
	quotaCtx, stopQuotas := context.WithCancel(shutdownSignal)
	defer stopQuotas()
	go quotas.Run(quotaCtx)

	idleConnsClosed := make(chan struct{})
	go func() {
		<-shutdownSignal.Done()
		log.Println("shutting down...")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("shutdown failed: %v", err)
		}
		close(idleConnsClosed)
	}()

	log.Printf("cmdcode2api listening on http://%s", addr)
	log.Printf("client keys: %d configured, %d enabled", keys.Len(), keys.EnabledCount())
	catalog := getModelCatalog()
	loadedModels := len(catalog)
	availableCount := 0
	for _, model := range catalog {
		if !model.Hidden && cfg.IsModelExposed(model.ID) {
			availableCount++
		}
	}
	log.Printf("models: %d loaded, %d available", loadedModels, availableCount)
	if cfg.WebUIEnabled() {
		log.Printf("webui available at http://%s/webui", addr)
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-idleConnsClosed
	return nil
}
