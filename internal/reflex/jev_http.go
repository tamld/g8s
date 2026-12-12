package reflex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	jevStatusOverloaded     = 529
	defaultContextPacketCap = 32768
)

func jevRetryBackoff() []time.Duration {
	if raw := strings.TrimSpace(os.Getenv("G8S_JEV_RETRY_BACKOFF_MS")); raw != "" {
		parts := strings.Split(raw, ",")
		out := make([]time.Duration, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			ms, err := strconv.Atoi(p)
			if err != nil || ms < 0 {
				continue
			}
			out = append(out, time.Duration(ms)*time.Millisecond)
		}
		if len(out) > 0 {
			return out
		}
	}
	return []time.Duration{50 * time.Millisecond, 120 * time.Millisecond}
}

func isJevRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == jevStatusOverloaded
}

// capContextPacketState bounds serialized context broker payloads before Jev state attachment.
func capContextPacketState(cp any, maxBytes int) any {
	if cp == nil {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultContextPacketCap
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return cp
	}
	if len(raw) <= maxBytes {
		return cp
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return map[string]any{
		"context_packet_truncated": true,
		"context_packet_bytes":     len(raw),
		"context_packet_preview":   string(raw[:cut]),
	}
}

// postJevHTTPWithSlot posts body to Jev and returns the response together with the
// pool slot of the key that answered. A 401/403 marks that key bad for the rest of
// the process and moves to the next key at once; when every key is bad it returns an
// "all keys rejected" error without sleeping. Transport errors, 429 and 529 keep the
// bounded rotate-then-backoff behaviour (#1074).
func (g *ReflexGate) postJevHTTPWithSlot(ctx context.Context, body []byte) (*http.Response, int, error) {
	backoffs := jevRetryBackoff()
	maxRetryableAttempts := 1 + len(backoffs)

	g.mu.Lock()
	if len(g.keys) == 0 {
		g.mu.Unlock()
		return nil, -1, fmt.Errorf("no api key configured")
	}
	if g.badKeys == nil {
		g.badKeys = make(map[int]bool)
	}
	g.mu.Unlock()

	var lastErr error
	retryableAttempts := 0

	for {
		g.mu.Lock()
		idx := g.keyIdx % len(g.keys)
		// Find next non-bad key
		startIdx := idx
		for g.badKeys[idx] {
			g.keyIdx = (g.keyIdx + 1) % len(g.keys)
			idx = g.keyIdx % len(g.keys)
			if idx == startIdx {
				g.mu.Unlock()
				return nil, -1, fmt.Errorf("all keys rejected")
			}
		}
		key := g.keys[idx]
		g.mu.Unlock()

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, -1, err
		}
		httpReq.Header.Set("Authorization", "Bearer "+key)
		httpReq.Header.Set("Content-Type", "application/json")

		resp, err := g.client.Do(httpReq)
		if err != nil {
			lastErr = err
			retryableAttempts++
			g.mu.Lock()
			if len(g.keys) > 1 {
				g.keyIdx = (g.keyIdx + 1) % len(g.keys)
			}
			g.mu.Unlock()
			if retryableAttempts >= maxRetryableAttempts {
				return nil, -1, lastErr
			}
			delay := backoffs[retryableAttempts-1]
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, -1, ctx.Err()
			case <-timer.C:
			}
			continue
		}

		switch code := resp.StatusCode; {
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			resp.Body.Close()
			g.mu.Lock()
			g.badKeys[idx] = true
			// Check if all keys are now bad
			allBad := true
			for i := range g.keys {
				if !g.badKeys[i] {
					allBad = false
					break
				}
			}
			if allBad {
				g.mu.Unlock()
				return nil, -1, fmt.Errorf("all keys rejected")
			}
			g.keyIdx = (g.keyIdx + 1) % len(g.keys)
			g.mu.Unlock()
			continue
		case isJevRetryableStatus(code):
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d from Jev", resp.StatusCode)
			retryableAttempts++
			g.mu.Lock()
			if len(g.keys) > 1 {
				g.keyIdx = (g.keyIdx + 1) % len(g.keys)
			}
			g.mu.Unlock()
			if retryableAttempts >= maxRetryableAttempts {
				return nil, -1, lastErr
			}
			delay := backoffs[retryableAttempts-1]
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, -1, ctx.Err()
			case <-timer.C:
			}
			continue
		default:
			return resp, idx, nil
		}
	}
}

// postJevHTTPWithRetry is postJevHTTPWithSlot for callers that do not report the key slot.
func (g *ReflexGate) postJevHTTPWithRetry(ctx context.Context, body []byte) (*http.Response, error) {
	resp, _, err := g.postJevHTTPWithSlot(ctx, body)
	return resp, err
}

// keyAt returns the raw key at slot, or "" when slot is out of range. Callers must mask it.
func (g *ReflexGate) keyAt(slot int) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if slot < 0 || slot >= len(g.keys) {
		return ""
	}
	return g.keys[slot]
}

// slotLabel formats slot as "<n>/<pool size>" for telemetry, or "" when slot is out of range.
func (g *ReflexGate) slotLabel(slot int) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if slot < 0 || slot >= len(g.keys) {
		return ""
	}
	return fmt.Sprintf("%d/%d", slot+1, len(g.keys))
}
