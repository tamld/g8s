package provider

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const DefaultStreamIdleTimeout = 60 * time.Second

type idleReader struct {
	io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (r idleReader) Read(buf []byte) (int, error) {
	n, err := r.Reader.Read(buf)
	if n > 0 {
		r.timer.Reset(r.idle)
	}
	return n, err
}

// Start the idle timer before waiting for headers. Reset it below the buffered
// reader so even partial events count, without extending the parent deadline.
func (p *OpenAIProvider) runHTTP(req *http.Request, spec Spec, h *asyncRequestHandle, eff requestEffortResolution, protocol string) {
	ctx, cancel := context.WithCancelCause(req.Context())
	defer cancel(nil)
	var timer *time.Timer
	idle := spec.IdleTimeout
	if spec.Stream {
		if idle <= 0 {
			idle = DefaultStreamIdleTimeout
		}
		timer = time.AfterFunc(idle, func() {
			cancel(fmt.Errorf("stream idle timeout: no response bytes for %s", idle))
		})
		defer timer.Stop()
	}

	resp, err := p.clientForTimeout(spec.Timeout).Do(req.WithContext(ctx))
	var rc Receipt
	if err == nil {
		defer resp.Body.Close()
		var body io.Reader = resp.Body
		if timer != nil {
			timer.Reset(idle)
			body = idleReader{body, timer, idle}
		}
		rc = p.decodeHTTPResponse(resp, body, h, protocol, spec.Stream)
		if rc.Status == "COMPLETED" && strings.TrimSpace(rc.Stdout) == "" {
			rc.Status, rc.ExitCode, rc.Stderr = "FAILED", 1, "empty final answer from provider"
		}
	}
	if err != nil || ctx.Err() != nil {
		rc, err = httpFailure(ctx, protocol, err)
	}
	p.applyEffortTelemetry(&rc, eff)
	h.complete(rc, err)
}

func httpFailure(ctx context.Context, protocol string, err error) (Receipt, error) {
	status, code := "FAILED", 1
	var refused *TLSIssuerRefusedError
	switch cause := context.Cause(ctx); {
	case errors.As(err, &refused):
		err = refused
	case cause != nil:
		err = cause
		status, code = "TIMEOUT", -1
		if errors.Is(err, context.Canceled) {
			status = "CANCELLED"
		}
	default:
		err = fmt.Errorf("%s request failed: %w", protocol, err)
	}
	return Receipt{Status: status, Stderr: err.Error(), ExitCode: code}, err
}

func (p *OpenAIProvider) decodeHTTPResponse(resp *http.Response, body io.Reader, h *asyncRequestHandle, protocol string, stream bool) Receipt {
	if resp.StatusCode != http.StatusOK {
		return p.httpStatusFailure(resp.StatusCode, body, protocol)
	}
	br := bufio.NewReader(body)
	sse := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") ||
		(stream && !isJSONStreamStart(br))
	if protocol == "anthropic" {
		if sse {
			return p.consumeAnthropicSSE(br, h)
		}
		return decodeAnthropicResponse(br, h)
	}
	if sse {
		return p.consumeOpenAISSE(br, h)
	}
	return decodeOpenAIResponse(br, h)
}

func (p *OpenAIProvider) httpStatusFailure(status int, body io.Reader, protocol string) Receipt {
	data, err := io.ReadAll(io.LimitReader(body, 4<<20))
	if err != nil {
		return Receipt{Status: "FAILED", Stderr: fmt.Sprintf("read HTTP %d response: %v", status, err), ExitCode: 1}
	}
	msg := fmt.Sprintf("%s returned status %d: %s", p.name, status, data)
	if protocol == "chat" && status == http.StatusBadRequest {
		lower := strings.ToLower(string(data))
		if strings.Contains(lower, "unsupported ide tool") || strings.Contains(lower, "protocol mismatch") {
			msg += " (hint: upstream returned HTTP 400 protocol/tool mismatch on the chat-completions surface; verify the provider protocol or use a native CLI adapter / compatible chat-completions model)"
		}
	}
	return Receipt{Status: "FAILED", Stderr: msg, ExitCode: 1}
}
