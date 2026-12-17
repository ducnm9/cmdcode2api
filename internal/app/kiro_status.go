package app

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cmdcode2api/internal/i18n"
)

// Kiro states reported to the WebUI.
const (
	kiroStateDisabled    = "disabled"    // kiro.enabled is off
	kiroStateUnavailable = "unavailable" // kiro-cli is not on PATH
	kiroStateNoKey       = "no_key"      // KIRO_API_KEY is not set
	kiroStateError       = "error"       // the latest request failed
	kiroStateReady       = "ready"
)

// kiroStats are the runtime counters behind the WebUI Kiro card. They are
// in-memory only: Kiro bills credits, which usage.json has no field for, and
// a restart resetting them is acceptable for an experimental backend.
type kiroStats struct {
	active   atomic.Int64
	requests atomic.Int64
	failures atomic.Int64

	mu            sync.Mutex
	credits       float64
	lastSuccessAt time.Time
	lastErrorAt   time.Time
	lastError     string // English source; localized per request

	versionMu sync.Mutex
	version   string // cached once kiro-cli --version succeeds
}

// record folds one finished request into the stats. A client that hangs up
// is not a Kiro failure, so a canceled context counts the request only.
func (s *kiroStats) record(res kiroResult, err error, now time.Time) {
	s.requests.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credits += res.credits
	switch {
	case err == nil:
		s.lastSuccessAt = now
	case errors.Is(err, context.Canceled):
	default:
		s.failures.Add(1)
		s.lastErrorAt = now
		s.lastError = kiroStatusError(err)
	}
}

// kiroStatusError keeps only messages the gateway wrote itself, so the admin
// card never shows raw process output or host paths.
func kiroStatusError(err error) string {
	var upstreamErr *upstreamAPIError
	if errors.As(err, &upstreamErr) {
		return upstreamErr.Message
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "kiro request timed out"
	}
	return "kiro request failed"
}

// KiroStatus is the GET /admin/api/kiro payload. It never carries the
// KIRO_API_KEY value, only whether one is set.
type KiroStatus struct {
	Enabled          bool       `json:"enabled"`
	State            string     `json:"state"`
	Binary           string     `json:"binary,omitempty"`
	BinaryPath       string     `json:"binary_path,omitempty"`
	Version          string     `json:"version,omitempty"`
	APIKeyConfigured bool       `json:"api_key_configured"`
	Models           []string   `json:"models,omitempty"`
	Active           int64      `json:"active"`
	MaxConcurrent    int        `json:"max_concurrent"`
	Requests         int64      `json:"requests"`
	Failures         int64      `json:"failures"`
	Credits          float64    `json:"credits"`
	LastSuccessAt    *time.Time `json:"last_success_at,omitempty"`
	LastErrorAt      *time.Time `json:"last_error_at,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	HomeDir          string     `json:"home_dir,omitempty"`
}

// Status snapshots the provider for the admin API.
func (p *KiroProvider) Status(ctx context.Context) KiroStatus {
	if p == nil {
		return KiroStatus{State: kiroStateDisabled}
	}
	st := KiroStatus{
		Enabled:          true,
		Binary:           p.binary,
		APIKeyConfigured: strings.TrimSpace(p.getenv("KIRO_API_KEY")) != "",
		Models:           append([]string(nil), p.models...),
		Active:           p.stats.active.Load(),
		MaxConcurrent:    cap(p.sem),
		Requests:         p.stats.requests.Load(),
		Failures:         p.stats.failures.Load(),
		HomeDir:          p.home,
	}
	p.stats.mu.Lock()
	st.Credits = p.stats.credits
	if !p.stats.lastSuccessAt.IsZero() {
		at := p.stats.lastSuccessAt
		st.LastSuccessAt = &at
	}
	if !p.stats.lastErrorAt.IsZero() {
		at := p.stats.lastErrorAt
		st.LastErrorAt = &at
		st.LastError = p.stats.lastError
	}
	p.stats.mu.Unlock()

	path, err := exec.LookPath(p.binary)
	switch {
	case err != nil:
		st.State = kiroStateUnavailable
		return st
	case !st.APIKeyConfigured:
		st.State = kiroStateNoKey
	case st.LastErrorAt != nil && (st.LastSuccessAt == nil || st.LastErrorAt.After(*st.LastSuccessAt)):
		st.State = kiroStateError
	default:
		st.State = kiroStateReady
	}
	st.BinaryPath = path
	st.Version = p.cliVersion(ctx)
	return st
}

// cliVersion runs `kiro-cli --version` once and caches a success. The WebUI
// polls every few seconds, and the binary does not change while we run.
func (p *KiroProvider) cliVersion(ctx context.Context) string {
	p.stats.versionMu.Lock()
	defer p.stats.versionMu.Unlock()
	if p.stats.version != "" {
		return p.stats.version
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := p.newCmd(ctx, p.binary, "--version").Output()
	if err != nil {
		return ""
	}
	p.stats.version = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "kiro-cli"))
	return p.stats.version
}

func handleAdminKiro(kiro *KiroProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st := kiro.Status(r.Context())
		if st.LastError != "" {
			st.LastError = i18n.Message(i18n.FromRequest(r), st.LastError)
		}
		writeAdminJSON(w, http.StatusOK, st)
	}
}
