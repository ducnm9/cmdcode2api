package app

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A client that goes away must release the upstream request; otherwise every
// abandoned turn keeps consuming the account's quota.
func TestAnthropicClientDisconnectCancelsUpstream(t *testing.T) {
	t.Chdir(t.TempDir())
	released := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, "data: {\"type\":\"text-delta\",\"text\":\"a\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(released)
	}))
	defer upstream.Close()
	returned := make(chan struct{})
	handler := handleAnthropicMessages(NewCCClient("cc", upstream.URL), nil, &Config{}, &UsageTracker{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(w, r)
		close(returned)
	}))
	defer gateway.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gateway.URL, strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	for name, ch := range map[string]chan struct{}{"upstream request": released, "handler": returned} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s still running after the client disconnected", name)
		}
	}
}

// Concurrent turns with aggressive pings must neither mix nor interleave
// frames. Run with -race.
func TestAnthropicConcurrentStreamsStayIsolated(t *testing.T) {
	t.Chdir(t.TempDir())
	previous := anthropicPingInterval
	anthropicPingInterval = time.Millisecond
	defer func() { anthropicPingInterval = previous }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got CCRequest
		json.NewDecoder(r.Body).Decode(&got)
		text := got.Params.Messages[0].Content[0].Text
		for i := 0; i < 20; i++ {
			fmt.Fprintf(w, "data: {\"type\":\"text-delta\",\"text\":%q}\n\n", text+",")
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
		io.WriteString(w, "data: {\"type\":\"finish\",\"finishReason\":\"stop\",\"totalUsage\":{\"inputTokens\":1,\"outputTokens\":1}}\n\n")
	}))
	defer upstream.Close()
	usage := &UsageTracker{}
	gateway := httptest.NewServer(handleAnthropicMessages(NewCCClient("cc", upstream.URL), nil, &Config{}, usage))
	defer gateway.Close()

	const n = 60
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(gateway.URL, "application/json", strings.NewReader(fmt.Sprintf(`{"model":"m","stream":true,"messages":[{"role":"user","content":"u%d"}]}`, i)))
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			var text strings.Builder
			for _, frame := range strings.Split(strings.TrimSpace(string(body)), "\n\n") {
				_, data, _ := strings.Cut(frame, "\ndata: ")
				var ev struct {
					Type  string
					Delta struct{ Text string }
				}
				if err := json.Unmarshal([]byte(data), &ev); err != nil {
					t.Errorf("corrupt frame %q: %v", frame, err)
					return
				}
				text.WriteString(ev.Delta.Text)
			}
			if want := strings.Repeat(fmt.Sprintf("u%d,", i), 20); text.String() != want {
				t.Errorf("stream %d got %q", i, text.String())
			}
			if !strings.HasSuffix(string(body), "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n") {
				t.Errorf("stream %d does not end with message_stop", i)
			}
		}()
	}
	wg.Wait()
	if got := usage.TotalRequests.Load(); got != n {
		t.Fatalf("recorded %d requests, want %d", got, n)
	}
}

func TestAnthropicOversizedBody(t *testing.T) {
	rec, _, _, _ := anthropicCall(t, `{"model":"`+strings.Repeat("x", maxChatRequestBytes)+`"}`, nil)
	assertAnthropicError(t, rec, 413, "request_too_large", "too large")
}

func TestAnthropicMessagesWithoutContent(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"user","content":[]}]}`,
		`{"model":"m","system":"s","messages":[{"role":"system","content":[]}]}`,
	} {
		rec, _, _, _ := anthropicCall(t, body, nil)
		assertAnthropicError(t, rec, 400, "invalid_request_error", "messages")
	}
}

// FuzzAnthropicToChat checks that no client JSON can panic the converters.
func FuzzAnthropicToChat(f *testing.F) {
	f.Add(`{"model":"m","system":[{"type":"text","text":"s"}],"tools":[{"name":"T","input_schema":{}}],"tool_choice":{"type":"any"},"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","data":"QQ=="}}]}]},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"T","input":null}]}]}`)
	f.Add(`{"model":"m","messages":[{"role":"system","content":null},{"role":"user"}]}`)
	f.Fuzz(func(t *testing.T, body string) {
		var req anthropicRequest
		if json.Unmarshal([]byte(body), &req) != nil {
			return
		}
		if chat, err := anthropicToChat(&req); err == nil {
			_, _ = openAIToCC(chat)
		}
	})
}

// ====================== benchmarks: Anthropic vs OpenAI path ======================

type discardFlusher struct{ h http.Header }

func (d discardFlusher) Header() http.Header         { return d.h }
func (d discardFlusher) Write(p []byte) (int, error) { return len(p), nil }
func (d discardFlusher) WriteHeader(int)             {}
func (d discardFlusher) Flush()                      {}

func BenchmarkStream(b *testing.B) {
	sse := strings.Repeat("data: {\"type\":\"text-delta\",\"text\":\"hello world \"}\n\n", 2000) +
		"data: {\"type\":\"finish\",\"finishReason\":\"stop\",\"totalUsage\":{\"inputTokens\":1,\"outputTokens\":2}}\n\n"
	body := func() *http.Response { return &http.Response{Body: io.NopCloser(strings.NewReader(sse))} }
	b.Run("openai", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			handleStream(discardFlusher{http.Header{}}, body(), "m", &UsageTracker{}, &Config{})
		}
	})
	b.Run("anthropic", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			anthropicStream(discardFlusher{http.Header{}}, body(), &anthropicRequest{Model: "m"}, &UsageTracker{}, &Config{})
		}
	})
}

// BenchmarkRequest decodes and converts a long agent conversation: 200 tool
// turns of 8 KB each plus five 1 MB images.
func BenchmarkRequest(b *testing.B) {
	out, _ := json.Marshal(strings.Repeat("line of output\n", 550))
	image := base64.StdEncoding.EncodeToString(make([]byte, 1<<20))
	var openai, anthropic []string
	for i := 0; i < 200; i++ {
		openai = append(openai,
			fmt.Sprintf(`{"role":"assistant","content":"ok","tool_calls":[{"id":"t%d","type":"function","function":{"name":"Read","arguments":"{\"a\":1}"}}]}`, i),
			fmt.Sprintf(`{"role":"tool","tool_call_id":"t%d","content":%s}`, i, out))
		anthropic = append(anthropic,
			fmt.Sprintf(`{"role":"assistant","content":[{"type":"text","text":"ok"},{"type":"tool_use","id":"t%d","name":"Read","input":{"a":1}}]}`, i),
			fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t%d","content":%s}]}`, i, out))
	}
	for i := 0; i < 5; i++ {
		openai = append(openai, `{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,`+image+`"}}]}`)
		anthropic = append(anthropic, `{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+image+`"}}]}`)
	}
	wrap := func(msgs []string) []byte {
		return []byte(`{"model":"m","messages":[` + strings.Join(msgs, ",") + `]}`)
	}
	run := func(name string, body []byte, convert func() (*ChatRequest, error)) {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				chat, err := convert()
				if err != nil {
					b.Fatal(err)
				}
				if _, err := openAIToCC(chat); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	o, a := wrap(openai), wrap(anthropic)
	run("openai", o, func() (*ChatRequest, error) {
		var req ChatRequest
		return &req, json.Unmarshal(o, &req)
	})
	run("anthropic", a, func() (*ChatRequest, error) {
		var req anthropicRequest
		if err := json.Unmarshal(a, &req); err != nil {
			return nil, err
		}
		return anthropicToChat(&req)
	})
}
