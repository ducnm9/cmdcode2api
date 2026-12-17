package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waitKiroReady(t *testing.T, p *KiroProvider, want int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for p.pool.readyCount() != want {
		if time.Now().After(deadline) {
			t.Fatalf("pool ready = %d, want %d", p.pool.readyCount(), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func collectKiro(t *testing.T, p *KiroProvider, turn kiroTurn) (string, kiroResult) {
	t.Helper()
	var out strings.Builder
	res, err := p.Run(context.Background(), turn, func(d kiroDelta) error {
		if !d.reasoning {
			out.WriteString(d.text)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String(), res
}

func TestKiroPoolServesWarmSession(t *testing.T) {
	p := newTestKiroProviderPrewarm(t, "pool", 1)
	p.Start()
	waitKiroReady(t, p, 1)

	got, res := collectKiro(t, p, kiroTurn{model: "claude-sonnet-4.6", system: "be terse", prompt: "hello"})
	if !res.timing.warm || res.timing.start != 0 || res.timing.session != 0 {
		t.Fatalf("turn should use the warm session: %+v", res.timing)
	}
	for _, want := range []string{
		"agent=" + kiroPoolAgent,
		"model=claude-sonnet-4.6",
		"tools=0",
		"prompt=<system_instructions>\nbe terse\n</system_instructions>\n\nhello",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("reply missing %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, `agent_prompt="`+kiroPoolSystemPrompt) {
		t.Fatalf("pool agent must carry the fixed pool prompt:\n%s", got)
	}

	// The used session is never reused; a fresh one replaces it.
	waitKiroReady(t, p, 1)
	got, _ = collectKiro(t, p, kiroTurn{model: "auto", prompt: "plain"})
	if !strings.Contains(got, "model=auto") || !strings.HasSuffix(got, "prompt=plain") {
		t.Fatalf("auto without system must send the prompt verbatim:\n%s", got)
	}

	p.Close()
	if n := p.pool.readyCount(); n != 0 {
		t.Fatalf("Close left %d idle sessions", n)
	}
}

func TestKiroPoolColdStartsWithoutKey(t *testing.T) {
	p := newTestKiroProviderPrewarm(t, "pool", 1)
	p.getenv = func(string) string { return "" }
	got, res := collectKiro(t, p, kiroTurn{model: "auto", prompt: "hi"})
	if res.timing.warm || !strings.Contains(got, "agent="+kiroPoolAgent) {
		t.Fatalf("want a cold pool-agent session, got warm=%t %s", res.timing.warm, got)
	}
	if res.timing.start <= 0 {
		t.Fatalf("cold start must be timed: %+v", res.timing)
	}
	if n := p.pool.readyCount(); n != 0 {
		t.Fatalf("no key must not warm sessions, ready=%d", n)
	}
}

func TestKiroPoolRetiresAgedSessions(t *testing.T) {
	p := newTestKiroProviderPrewarm(t, "pool", 1)
	p.Start()
	waitKiroReady(t, p, 1)
	p.pool.mu.Lock()
	old := p.pool.ready[0]
	p.pool.now = func() time.Time { return time.Now().Add(kiroPoolMaxAge + time.Second) }
	p.pool.mu.Unlock()

	p.pool.retire()
	if old.alive() {
		t.Fatal("an aged session must be killed")
	}
	if n := p.pool.readyCount(); n != 0 {
		t.Fatalf("aged session still ready: %d", n)
	}
}

func TestKiroPoolModelSwitchMustBeConfirmed(t *testing.T) {
	p := newTestKiroProviderPrewarm(t, "nomodel", 1)
	p.Start()
	waitKiroReady(t, p, 1)
	_, err := p.Run(context.Background(), kiroTurn{model: "claude-sonnet-4.6", prompt: "hi"}, func(kiroDelta) error { return nil })
	var upstreamErr *upstreamAPIError
	if !errors.As(err, &upstreamErr) || upstreamErr.Status != http.StatusBadGateway {
		t.Fatalf("unconfirmed model switch must fail closed, got %v", err)
	}
}

func TestKiroPoolHandlerStillEmulatesTools(t *testing.T) {
	usageFile = filepath.Join(t.TempDir(), "usage.json")
	p := newTestKiroProviderPrewarm(t, "pool", 1)
	h := kiroDispatch(p, &Config{}, &UsageTracker{}, func(http.ResponseWriter, *http.Request) {})
	rec := postChat(h, `{"model":"kiro/auto",`+kiroWeatherTools+`,"messages":[{"role":"user","content":"weather?"}]}`)
	var res ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	got := res.Choices[0].Message.Content.PlainText()
	if !strings.Contains(got, `"name":"get_weather"`) || !strings.Contains(got, "<system_instructions>") {
		t.Fatalf("tool catalog must reach the pooled session through the message:\n%s", got)
	}
}

func TestKiroTimingString(t *testing.T) {
	got := kiroTiming{warm: true, queue: 2 * time.Millisecond, ttft: 1500 * time.Millisecond, total: 3 * time.Second}.String()
	if got != "warm=true queue=2ms start=0ms session=0ms ttft=1500ms total=3000ms" {
		t.Fatalf("timing = %q", got)
	}
}

func TestKiroHomeDirFromEnv(t *testing.T) {
	env := func(k string) string {
		if k == "KIRO_HOME_DIR" {
			return "/data/kiro-home"
		}
		return ""
	}
	if got := kiroConfigWithEnv(KiroConfig{}, env).HomeDir; got != "/data/kiro-home" {
		t.Fatalf("home = %q", got)
	}
	if got := kiroConfigWithEnv(KiroConfig{HomeDir: "/cfg"}, env).HomeDir; got != "/cfg" {
		t.Fatalf("config.yaml must win over the env, got %q", got)
	}
}
