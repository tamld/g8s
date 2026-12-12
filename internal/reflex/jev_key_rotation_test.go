package reflex

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestJevKeyRotation_401Then200(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_API_KEY_FALLBACK", "")
	t.Setenv("TYPESAFE_API_KEYS", "")
	t.Setenv("G8S_JEV_RETRY_BACKOFF_MS", "1,1")

	var callsA, callsB atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer bad-key-AAAA1111" {
			callsA.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if auth == "Bearer good-key-BBBB2222" {
			callsB.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "jev-test",
				"answers": map[string]any{
					"risk_tier":      map[string]any{"type": "score", "score": 1, "confidence": 0.9},
					"sandbox_breach": map[string]any{"type": "noul", "noul": 0.05, "confidence": 0.9},
				},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
			})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer ts.Close()

	g := NewReflexGate(
		WithEndpoint(ts.URL),
		WithKeys([]string{"bad-key-AAAA1111", "good-key-BBBB2222"}),
		WithEnvFile(false),
	)
	ctx := context.Background()
	req := TriageRequest{
		TaskID:        "t",
		FilesModified: []string{"README.md"},
		DiffSummary:   "doc",
		AllowedPaths:  []string{"README.md"},
	}

	sig, err := g.EmitSignal(ctx, req)
	if err != nil {
		t.Fatalf("first EmitSignal: %v", err)
	}
	if sig.IsFallback {
		t.Errorf("first signal IsFallback=true, want false")
	}
	if sig.Source != "jev" {
		t.Errorf("first signal Source=%q, want jev", sig.Source)
	}
	if sig.KeySlot != "2/2" {
		t.Errorf("first signal KeySlot=%q, want 2/2", sig.KeySlot)
	}
	if callsA.Load() != 1 {
		t.Errorf("bad-key calls=%d, want 1", callsA.Load())
	}
	if callsB.Load() != 1 {
		t.Errorf("good-key calls=%d, want 1", callsB.Load())
	}

	sigBytes, _ := json.Marshal(sig)
	if bytes.Contains(sigBytes, []byte("bad-key-AAAA1111")) || bytes.Contains(sigBytes, []byte("good-key-BBBB2222")) {
		t.Errorf("signal JSON contains raw key: %s", string(sigBytes))
	}

	sig2, err := g.EmitSignal(ctx, req)
	if err != nil {
		t.Fatalf("second EmitSignal: %v", err)
	}
	if sig2.IsFallback || sig2.KeySlot != "2/2" {
		t.Errorf("second signal fallback=%v slot=%q, want live 2/2", sig2.IsFallback, sig2.KeySlot)
	}
	if callsA.Load() != 1 {
		t.Errorf("bad-key calls after second=%d, want 1", callsA.Load())
	}
	if callsB.Load() != 2 {
		t.Errorf("good-key calls after second=%d, want 2", callsB.Load())
	}
}

func TestJevKeyRotation_403Then200(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_API_KEY_FALLBACK", "")
	t.Setenv("TYPESAFE_API_KEYS", "")
	t.Setenv("G8S_JEV_RETRY_BACKOFF_MS", "1,1")

	var callsA, callsB atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer bad-key-AAAA1111" {
			callsA.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if auth == "Bearer good-key-BBBB2222" {
			callsB.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "jev-test",
				"answers": map[string]any{
					"risk_tier":      map[string]any{"type": "score", "score": 1, "confidence": 0.9},
					"sandbox_breach": map[string]any{"type": "noul", "noul": 0.05, "confidence": 0.9},
				},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
			})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer ts.Close()

	g := NewReflexGate(
		WithEndpoint(ts.URL),
		WithKeys([]string{"bad-key-AAAA1111", "good-key-BBBB2222"}),
		WithEnvFile(false),
	)
	ctx := context.Background()
	req := TriageRequest{
		TaskID:        "t",
		FilesModified: []string{"README.md"},
		DiffSummary:   "doc",
		AllowedPaths:  []string{"README.md"},
	}

	sig, err := g.EmitSignal(ctx, req)
	if err != nil {
		t.Fatalf("EmitSignal: %v", err)
	}
	if sig.IsFallback {
		t.Errorf("IsFallback=true, want false")
	}
	if sig.KeySlot != "2/2" {
		t.Errorf("KeySlot=%q, want 2/2", sig.KeySlot)
	}
	if callsA.Load() != 1 || callsB.Load() != 1 {
		t.Errorf("calls: bad=%d good=%d, want 1 each", callsA.Load(), callsB.Load())
	}
}

func TestJevKeyRotation_AllKeysRejected(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_API_KEY_FALLBACK", "")
	t.Setenv("TYPESAFE_API_KEYS", "")
	t.Setenv("G8S_JEV_RETRY_BACKOFF_MS", "2000,2000")

	var calls1, calls2 atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer bad1-key-CCCC3333" {
			calls1.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if auth == "Bearer bad2-key-DDDD4444" {
			calls2.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer ts.Close()

	g := NewReflexGate(
		WithEndpoint(ts.URL),
		WithKeys([]string{"bad1-key-CCCC3333", "bad2-key-DDDD4444"}),
		WithEnvFile(false),
	)
	ctx := context.Background()
	req := TriageRequest{
		TaskID:        "t",
		FilesModified: []string{"README.md"},
		DiffSummary:   "doc",
		AllowedPaths:  []string{"README.md"},
	}

	start := time.Now()
	sig, err := g.EmitSignal(ctx, req)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("EmitSignal returns a fallback signal, not an error: %v", err)
	}
	if !sig.IsFallback {
		t.Errorf("IsFallback=false, want true")
	}
	if !strings.Contains(sig.Reason, "all keys rejected") {
		t.Errorf("Reason=%q does not contain 'all keys rejected'", sig.Reason)
	}
	if calls1.Load() != 1 || calls2.Load() != 1 {
		t.Errorf("calls: bad1=%d bad2=%d, want 1 each", calls1.Load(), calls2.Load())
	}
	if elapsed >= time.Second {
		t.Errorf("elapsed=%v, want <1s (no backoff sleep on auth rejections)", elapsed)
	}
}

func TestJevKeyRotation_429Then200(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_API_KEY_FALLBACK", "")
	t.Setenv("TYPESAFE_API_KEYS", "")
	t.Setenv("G8S_JEV_RETRY_BACKOFF_MS", "1,1")

	var calls1, calls2 atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer k1-key-EEEE5555" {
			calls1.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if auth == "Bearer k2-key-FFFF6666" {
			calls2.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "jev-test",
				"answers": map[string]any{
					"risk_tier":      map[string]any{"type": "score", "score": 1, "confidence": 0.9},
					"sandbox_breach": map[string]any{"type": "noul", "noul": 0.05, "confidence": 0.9},
				},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
			})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer ts.Close()

	g := NewReflexGate(
		WithEndpoint(ts.URL),
		WithKeys([]string{"k1-key-EEEE5555", "k2-key-FFFF6666"}),
		WithEnvFile(false),
	)
	ctx := context.Background()
	req := TriageRequest{
		TaskID:        "t",
		FilesModified: []string{"README.md"},
		DiffSummary:   "doc",
		AllowedPaths:  []string{"README.md"},
	}

	sig, err := g.EmitSignal(ctx, req)
	if err != nil {
		t.Fatalf("EmitSignal: %v", err)
	}
	if sig.IsFallback {
		t.Errorf("IsFallback=true, want false")
	}
	if sig.KeySlot != "2/2" {
		t.Errorf("KeySlot=%q, want 2/2", sig.KeySlot)
	}
	if calls1.Load() != 1 || calls2.Load() != 1 {
		t.Errorf("calls: k1=%d k2=%d, want 1 each", calls1.Load(), calls2.Load())
	}
}
