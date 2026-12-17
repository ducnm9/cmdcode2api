package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func newStatusTestProvider(t *testing.T, mode, apiKey string) *KiroProvider {
	t.Helper()
	p := newTestKiroProvider(t, mode)
	// The test binary itself stands in for kiro-cli on PATH.
	p.binary = os.Args[0]
	p.getenv = func(k string) string {
		if k == "KIRO_API_KEY" {
			return apiKey
		}
		return ""
	}
	return p
}

func getKiroStatus(t *testing.T, p *KiroProvider, lang string) (KiroStatus, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/api/kiro", nil)
	if lang != "" {
		req.Header.Set("Accept-Language", lang)
	}
	handleAdminKiro(p)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("admin status must not be cached")
	}
	var st KiroStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	return st, rec.Body.String()
}

func TestKiroStatusDisabled(t *testing.T) {
	st, _ := getKiroStatus(t, nil, "")
	if st.Enabled || st.State != kiroStateDisabled {
		t.Fatalf("status = %+v", st)
	}
}

func TestKiroStatusStates(t *testing.T) {
	missing := newStatusTestProvider(t, "", "k")
	missing.binary = "definitely-not-kiro-cli-on-path"
	if st, _ := getKiroStatus(t, missing, ""); st.State != kiroStateUnavailable || st.BinaryPath != "" {
		t.Fatalf("missing binary: %+v", st)
	}
	if st, _ := getKiroStatus(t, newStatusTestProvider(t, "", ""), ""); st.State != kiroStateNoKey || st.APIKeyConfigured {
		t.Fatalf("no key: %+v", st)
	}
	st, _ := getKiroStatus(t, newStatusTestProvider(t, "", "k"), "")
	if st.State != kiroStateReady || st.Version != "9.9.9" || st.MaxConcurrent != kiroDefaultConcurrent {
		t.Fatalf("ready: %+v", st)
	}
	if strings.Join(st.Models, ",") != "auto,claude-sonnet-4.6" {
		t.Fatalf("models = %v", st.Models)
	}
}

func TestKiroStatusNeverLeaksKey(t *testing.T) {
	_, body := getKiroStatus(t, newStatusTestProvider(t, "", "ksk_super_secret_value"), "")
	if strings.Contains(body, "ksk_super_secret_value") {
		t.Fatalf("status leaked the API key: %s", body)
	}
	if !strings.Contains(body, `"api_key_configured":true`) {
		t.Fatalf("missing api_key_configured: %s", body)
	}
}

func TestKiroStatusTracksRequests(t *testing.T) {
	p := newStatusTestProvider(t, "", "k")
	if _, err := p.Run(context.Background(), kiroTurn{model: "auto", prompt: "hi"}, func(kiroDelta) error { return nil }); err != nil {
		t.Fatal(err)
	}
	st, _ := getKiroStatus(t, p, "")
	if st.Requests != 1 || st.Failures != 0 || st.Credits != 0.25 || st.LastSuccessAt == nil || st.Active != 0 || st.State != kiroStateReady {
		t.Fatalf("after success: %+v", st)
	}

	// The fake agent rejects session/new as unauthenticated.
	failing := newStatusTestProvider(t, "auth", "k")
	if _, err := failing.Run(context.Background(), kiroTurn{model: "auto", prompt: "hi"}, func(kiroDelta) error { return nil }); err == nil {
		t.Fatal("expected auth failure")
	}
	st, _ = getKiroStatus(t, failing, "")
	if st.State != kiroStateError || st.Failures != 1 || st.LastError != "kiro-cli is not authenticated on the gateway: set KIRO_API_KEY" {
		t.Fatalf("after failure: %+v", st)
	}
	st, _ = getKiroStatus(t, failing, "vi")
	if st.LastError != "kiro-cli chưa được xác thực trên gateway: hãy đặt KIRO_API_KEY" {
		t.Fatalf("last error not localized: %q", st.LastError)
	}
}

func TestKiroStatsRecord(t *testing.T) {
	var s kiroStats
	now := time.Now()
	s.record(kiroResult{credits: 0.5}, nil, now)
	s.record(kiroResult{}, context.Canceled, now.Add(time.Second))
	if s.requests.Load() != 2 || s.failures.Load() != 0 || !s.lastErrorAt.IsZero() {
		t.Fatal("a client hang-up must not count as a Kiro failure")
	}
	s.record(kiroResult{}, errors.New("/home/secret/path exploded"), now.Add(2*time.Second))
	if s.lastError != "kiro request failed" || s.failures.Load() != 1 {
		t.Fatalf("raw errors must not reach the card: %q", s.lastError)
	}
	s.record(kiroResult{}, context.DeadlineExceeded, now.Add(3*time.Second))
	if s.lastError != "kiro request timed out" || s.credits != 0.5 {
		t.Fatalf("timeout: %q credits=%v", s.lastError, s.credits)
	}
}
