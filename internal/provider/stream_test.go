package provider

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/config"
)

const (
	chatChunk = "data: " + `{"choices":[{"delta":{"content":"ok"}}]}` + "\n\n"
	chatDone  = "data: [DONE]\n\n"
	anthChunk = "data: " + `{"type":"content_block_delta","delta":{"text":"ok"}}` + "\n\n"
	anthDone  = "data: " + `{"type":"message_stop"}` + "\n\n"
)

func callTestHTTP(t *testing.T, p *OpenAIProvider, spec Spec) (Receipt, error) {
	t.Helper()
	spec.Model = "test"
	h, err := p.StartRequest(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return h.Wait(t.Context())
}

func TestHTTPAnswerValidation(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, body, wantErr string
		stream                        bool
	}{
		{"cut chat", "openai", chatChunk, "[DONE]", true},
		{"cut messages", "anthropic", anthChunk, "message_stop", true},
		{"chat error", "openai", chatChunk + "event: error\ndata: {}\n\n" + chatDone, "error", true},
		{"messages error", "anthropic", anthChunk + "event: error\ndata: {}\n\n" + anthDone, "error", true},
		{"error payload", "openai", chatChunk + "data: {\"error\":{}}\n\n" + chatDone, "error", true},
		{"error type", "anthropic", anthChunk + "data: {\"type\":\"error\"}\n\n" + anthDone, "error", true},
		{"empty chat stream", "openai", chatDone, "empty", true},
		{"empty messages stream", "anthropic", anthDone, "empty", true},
		{"empty chat", "openai", `{"choices":[{"message":{"content":" "}}]}`, "empty", false},
		{"empty text", "anthropic", `{"content":[{"type":"text","text":""}]}`, "empty", false},
		{"reasoning", "openai", `{"choices":[{"message":{"reasoning_content":"ok"}}]}`, "", false},
		{"reasoning stream", "openai", strings.Replace(chatChunk, "content", "reasoning_content", 1) + chatDone, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					if _, err := io.WriteString(w, tc.body); err != nil {
						t.Error(err)
					}
				}
			}))
			defer srv.Close()
			p := NewHTTPProviderFromConfig(config.ProviderEntry{Name: "test", BaseURL: srv.URL, Protocol: tc.protocol})
			rc, err := callTestHTTP(t, p, Spec{Stream: tc.stream})
			if tc.wantErr == "" {
				if err != nil || rc.Stdout != "ok" {
					t.Fatalf("receipt = %+v, err = %v", rc, err)
				}
				return
			}
			if err == nil || rc.Status != "FAILED" || rc.ExitCode == 0 || !strings.Contains(rc.Stderr, tc.wantErr) {
				t.Fatalf("want failure containing %q, got %+v, err = %v", tc.wantErr, rc, err)
			}
		})
	}
}

func TestStreamingTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr string
		idle, total   time.Duration
	}{
		{"before headers", "idle timeout", 100 * time.Millisecond, 3 * time.Second},
		{"steady bytes", "", 300 * time.Millisecond, 3 * time.Second},
		{"total", "deadline exceeded", time.Second, 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					return
				}
				if tc.name == "before headers" {
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Error(err)
					}
					select {
					case <-r.Context().Done():
					case <-time.After(4 * time.Second):
						t.Error("request was not cancelled")
					}
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				// Even bytes inside an unfinished event count as activity.
				for range 12 {
					if _, err := io.WriteString(w, " "); err != nil {
						return
					}
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
					select {
					case <-r.Context().Done():
						return
					case <-time.After(40 * time.Millisecond):
					}
				}
				if _, err := io.WriteString(w, chatChunk+chatDone); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			p := NewOpenAIProvider("test", srv.URL, "")
			rc, err := callTestHTTP(t, p, Spec{Stream: true, IdleTimeout: tc.idle, Timeout: tc.total})
			if tc.wantErr == "" {
				if err != nil || rc.Stdout != "ok" {
					t.Fatalf("steady stream: got %+v, err = %v", rc, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) || rc.ExitCode == 0 {
				t.Fatalf("want %q, got %+v, err = %v", tc.wantErr, rc, err)
			}
		})
	}
}
