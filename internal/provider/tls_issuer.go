package provider

import (
	"crypto/tls"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/tamld/g8s/internal/config"
)

const CodeTLSIssuerRefused = "E_TLS_ISSUER_REFUSED"

// TLSIssuerRefusedError carries only the issuer, never request credentials.
type TLSIssuerRefusedError struct {
	Issuer string
}

func (e *TLSIssuerRefusedError) Error() string {
	return fmt.Sprintf("%s: refused TLS issuer %q", CodeTLSIssuerRefused, e.Issuer)
}

// TLSIssuerPolicy is immutable so pooled connections keep the same policy.
type TLSIssuerPolicy struct {
	allow, deny []string
}

func NewTLSIssuerPolicy(entry config.ProviderEntry) TLSIssuerPolicy {
	return TLSIssuerPolicy{slices.Clone(entry.TLSIssuerAllow), slices.Clone(entry.TLSIssuerDeny)}
}

func (p TLSIssuerPolicy) enabled() bool {
	return len(p.allow) != 0 || len(p.deny) != 0
}

func issuerMatches(issuer pkix.Name, patterns []string) bool {
	for _, pattern := range patterns {
		pattern = strings.ToLower(pattern)
		if strings.Contains(strings.ToLower(issuer.CommonName), pattern) {
			return true
		}
		for _, org := range issuer.Organization {
			if strings.Contains(strings.ToLower(org), pattern) {
				return true
			}
		}
	}
	return false
}

func (p TLSIssuerPolicy) verify(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return &TLSIssuerRefusedError{Issuer: "no peer certificate"}
	}
	issuer := cs.PeerCertificates[0].Issuer
	if issuerMatches(issuer, p.deny) || (len(p.allow) > 0 && !issuerMatches(issuer, p.allow)) {
		return &TLSIssuerRefusedError{Issuer: issuer.String()}
	}
	return nil
}

// Client isolates the connection pool from clients with other issuer rules.
// VerifyConnection also runs on resumed TLS sessions.
func (p TLSIssuerPolicy) Client(base *http.Client) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	if !p.enabled() {
		return base
	}
	client := *base
	rt := base.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	tr, ok := rt.(*http.Transport)
	if !ok || tr.DialTLS != nil || tr.DialTLSContext != nil { //nolint:staticcheck // the deprecated hook bypasses TLSClientConfig too
		// Custom TLS dialers can bypass TLSClientConfig.
		client.Transport = issuerTransport{}
		return &client
	}
	tr = tr.Clone()
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	previous := tr.TLSClientConfig.VerifyConnection
	tr.TLSClientConfig.VerifyConnection = func(cs tls.ConnectionState) error {
		if previous != nil {
			if err := previous(cs); err != nil {
				return err
			}
		}
		return p.verify(cs)
	}
	client.Transport = issuerTransport{tr}
	return &client
}

type issuerTransport struct {
	transport *http.Transport
}

func (t issuerTransport) CloseIdleConnections() {
	if t.transport != nil {
		t.transport.CloseIdleConnections()
	}
}

// RoundTrip checks every hop, including HTTPS to HTTP redirects.
func (t issuerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Hostname()
	localHTTP := req.URL.Scheme == "http" && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback())
	if t.transport != nil && (req.URL.Scheme == "https" || localHTTP) {
		return t.transport.RoundTrip(req)
	}
	refusal := &TLSIssuerRefusedError{Issuer: "no TLS issuer over plain HTTP"}
	if t.transport == nil {
		refusal.Issuer = "unverifiable custom transport"
	}
	if req.Body != nil {
		return nil, errors.Join(refusal, req.Body.Close())
	}
	return nil, refusal
}
