package reflex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rotationServer answers per bearer key: a status code, or 200 with a valid
// triage body when the key maps to http.StatusOK. It counts calls per key.
type keyCalls struct {
	mu sync.Mutex
	n  map[string]int32
}

func rotationServer(t *testing.T, statusByKey map[string]int) (*httptest.Server, *keyCalls) {
	t.Helper()
	calls := &keyCalls{n: map[string]int32{}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		calls.mu.Lock()
		calls.n[key]++
		calls.mu.Unlock()
		code, ok := statusByKey[key]
		if !ok {
			code = http.StatusBadRequest
		}
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "jev-test",
			"answers": map[string]any{
				"risk_tier":      map[string]any{"type": "score", "score": 1, "confidence": 0.9},
				"sandbox_breach": map[string]any{"type": "noul", "noul": 0.05, "confidence": 0.9},
			},
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
	}))
	t.Cleanup(ts.Close)
	return ts, calls
}

func callCount(calls *keyCalls, key string) int32 {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	return calls.n[key]
}

func rotationGate(t *testing.T, endpoint, backoff string, keys ...string) *ReflexGate {
	t.Helper()
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_API_KEY_FALLBACK", "")
	t.Setenv("TYPESAFE_API_KEYS", "")
	t.Setenv("G8S_JEV_RETRY_BACKOFF_MS", backoff)
	return NewReflexGate(WithEndpoint(endpoint), WithKeys(keys), WithEnvFile(false))
}

var rotationReq = TriageRequest{TaskID: "t", FilesModified: []string{"README.md"}, DiffSummary: "doc", AllowedPaths: []string{"README.md"}}

func TestJevKeyRotation_529ThenOKMasksKey(t *testing.T) {
	ts, calls := rotationServer(t, map[string]int{"k1-key-AAAA1111": 529, "k2-key-BBBB2222": http.StatusOK})
	g := rotationGate(t, ts.URL, "1,1", "k1-key-AAAA1111", "k2-key-BBBB2222")
	sig, err := g.EmitSignal(context.Background(), rotationReq)
	if err != nil || sig.IsFallback || sig.KeySlot != "2/2" {
		t.Fatalf("err=%v fallback=%v slot=%q, want live 2/2", err, sig.IsFallback, sig.KeySlot)
	}
	if sig.KeyUsed != MaskKey("k2-key-BBBB2222") || sig.KeyUsed == "k2-key-BBBB2222" {
		t.Fatalf("KeyUsed=%q, want masked %q", sig.KeyUsed, MaskKey("k2-key-BBBB2222"))
	}
	if callCount(calls, "k1-key-AAAA1111") != 1 || callCount(calls, "k2-key-BBBB2222") != 1 {
		t.Fatalf("calls k1=%d k2=%d, want 1 each", callCount(calls, "k1-key-AAAA1111"), callCount(calls, "k2-key-BBBB2222"))
	}
}

func TestJevKeyRotation_RetryableExhaustionIsBounded(t *testing.T) {
	ts, calls := rotationServer(t, map[string]int{"k1-key-AAAA1111": 429, "k2-key-BBBB2222": 529})
	g := rotationGate(t, ts.URL, "1,1", "k1-key-AAAA1111", "k2-key-BBBB2222")
	sig, err := g.EmitSignal(context.Background(), rotationReq)
	if err != nil || !sig.IsFallback {
		t.Fatalf("err=%v fallback=%v, want fallback signal", err, sig.IsFallback)
	}
	total := callCount(calls, "k1-key-AAAA1111") + callCount(calls, "k2-key-BBBB2222")
	if total != 3 {
		t.Fatalf("total attempts=%d, want 1+len(backoffs)=3", total)
	}
}

func TestJevKeyRotation_TransportErrorIsBounded(t *testing.T) {
	ts, _ := rotationServer(t, nil)
	url := ts.URL
	ts.Close() // connection refused on every attempt
	g := rotationGate(t, url, "1,1", "k1-key-AAAA1111", "k2-key-BBBB2222")
	start := time.Now()
	sig, err := g.EmitSignal(context.Background(), rotationReq)
	if err != nil || !sig.IsFallback {
		t.Fatalf("err=%v fallback=%v, want fallback signal", err, sig.IsFallback)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("transport failure not bounded: %v", time.Since(start))
	}
}

func TestJevKeyRotation_SingleKeyRejected(t *testing.T) {
	ts, calls := rotationServer(t, map[string]int{"only-key-CCCC3333": http.StatusUnauthorized})
	g := rotationGate(t, ts.URL, "2000,2000", "only-key-CCCC3333")
	start := time.Now()
	sig, err := g.EmitSignal(context.Background(), rotationReq)
	if err != nil || !sig.IsFallback || !strings.Contains(sig.Reason, "all keys rejected") {
		t.Fatalf("err=%v fallback=%v reason=%q", err, sig.IsFallback, sig.Reason)
	}
	if callCount(calls, "only-key-CCCC3333") != 1 || time.Since(start) >= time.Second {
		t.Fatalf("calls=%d elapsed=%v, want 1 call without backoff", callCount(calls, "only-key-CCCC3333"), time.Since(start))
	}
}

func TestJevKeyRotation_CtxCancelDuringBackoff(t *testing.T) {
	ts, _ := rotationServer(t, map[string]int{"k1-key-AAAA1111": 429})
	g := rotationGate(t, ts.URL, "5000,5000", "k1-key-AAAA1111")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := g.postJevHTTPWithSlot(ctx, []byte(`{}`))
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v elapsed=%v, want ctx error well before the 5s backoff", err, time.Since(start))
	}
}

func TestJevKeyRotation_ConcurrentEmit(t *testing.T) {
	ts, calls := rotationServer(t, map[string]int{"bad-key-AAAA1111": http.StatusUnauthorized, "good-key-BBBB2222": http.StatusOK})
	g := rotationGate(t, ts.URL, "1,1", "bad-key-AAAA1111", "good-key-BBBB2222")
	var wg sync.WaitGroup
	var fallbacks atomic.Int32
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if sig, err := g.EmitSignal(context.Background(), rotationReq); err != nil || sig.IsFallback {
				fallbacks.Add(1)
			}
		}()
	}
	wg.Wait()
	if fallbacks.Load() != 0 {
		t.Fatalf("%d of 16 concurrent signals fell back", fallbacks.Load())
	}
	if callCount(calls, "good-key-BBBB2222") != 16 {
		t.Fatalf("good-key calls=%d, want 16", callCount(calls, "good-key-BBBB2222"))
	}
}
