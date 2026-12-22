package provider

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/config"
)

// StartTLS lets the test install a leaf signed by a named CA before serving.
func inspectionServer(t *testing.T, handler http.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "Test Inspection CA", Organization: []string{"Example Trust"}},
		NotBefore:    time.Unix(0, 0), NotAfter: time.Unix(4102444800, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	leafPub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err = x509.CreateCertificate(rand.Reader, leaf, ca, leafPub, priv)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return srv, &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
}

func TestTLSIssuerPolicy(t *testing.T) {
	const secret = "test-key-never-log"
	t.Setenv("TEST_PROVIDER_KEY", secret)
	var requests atomic.Int32
	srv, client := inspectionServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("missing authorization")
		}
		if _, err := io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`); err != nil {
			t.Error(err)
		}
	}))
	entry := config.ProviderEntry{Name: "test", BaseURL: srv.URL, AuthEnv: "TEST_PROVIDER_KEY", TLSIssuerAllow: []string{"pEcTion ca"}}
	p := NewHTTPProviderFromConfig(entry).WithHTTPClient(client)
	rc, err := callTestHTTP(t, p, Spec{})
	if err != nil || rc.Stdout != "ok" || requests.Load() != 1 {
		t.Fatalf("allowed request: %v, receipt %+v, requests %d", err, rc, requests.Load())
	}
	requests.Store(0)
	entry.TLSIssuerDeny = []string{"EXAMPLE trust"}
	denied := NewHTTPProviderFromConfig(entry).WithHTTPClient(client)
	_, err = callTestHTTP(t, denied, Spec{})
	assertIssuerRefused(t, err, "Test Inspection CA")
	assertIssuerRefused(t, denied.Available(t.Context()), "Test Inspection CA")
	entry.TLSIssuerDeny = nil
	entry.TLSIssuerAllow = []string{"another issuer"}
	_, err = NewHTTPProviderFromConfig(entry).WithHTTPClient(client).DiscoverModels(t.Context())
	assertIssuerRefused(t, err, "Test Inspection CA")
	if requests.Load() != 0 {
		t.Fatalf("refused requests reached server: %d", requests.Load())
	}
}

func assertIssuerRefused(t *testing.T, err error, issuer string) {
	t.Helper()
	var refusal *TLSIssuerRefusedError
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), "E_TLS_ISSUER_REFUSED") ||
		!strings.Contains(err.Error(), issuer) || strings.Contains(err.Error(), "test-key-never-log") {
		t.Fatalf("unexpected refusal: %v", err)
	}
}

func TestTLSIssuerRedirects(t *testing.T) {
	var requests atomic.Int32
	target, client := inspectionServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	testTransport(t, client).TLSClientConfig.RootCAs.AddCert(redirect.Certificate())
	entry := config.ProviderEntry{Name: "test", BaseURL: redirect.URL, TLSIssuerDeny: []string{"inspection"}}
	err := NewHTTPProviderFromConfig(entry).WithHTTPClient(client).Available(t.Context())
	assertIssuerRefused(t, err, "Test Inspection CA")
	if requests.Load() != 0 {
		t.Fatal("redirect bypassed issuer policy")
	}
}

func TestTLSIssuerDoesNotReplaceHostnameVerification(t *testing.T) {
	srv, client := inspectionServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("server received a request despite hostname mismatch")
	}))
	testTransport(t, client).TLSClientConfig.ServerName = "wrong.invalid"
	entry := config.ProviderEntry{Name: "test", BaseURL: srv.URL, TLSIssuerAllow: []string{"inspection"}}
	err := NewHTTPProviderFromConfig(entry).WithHTTPClient(client).Available(t.Context())
	var mismatch x509.HostnameError
	if !errors.As(err, &mismatch) {
		t.Fatalf("expected hostname error, got %v", err)
	}
}

func TestTLSIssuerPoolProbe(t *testing.T) {
	srv, client := inspectionServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("pool probe bypassed issuer policy")
	}))
	path := filepath.Join(t.TempDir(), "providers.json")
	cfg := fmt.Sprintf(`{"providers":[{"class":"api_call","name":"test","slots":1,"allow_unlisted_models":true,"base_url":%q,"tls_issuer_deny":["inspection"]}]}`, srv.URL)
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := NewPoolRegistry(nil, nil, nil)
	reg.httpClient = client
	if err := reg.LoadProvidersJSON(path); err != nil {
		t.Fatal(err)
	}
	if info, err := reg.GetProvider("test"); err != nil || info.Status != StatusUnavailable {
		t.Fatalf("probe = %+v, err = %v", info, err)
	}
}

func TestTLSIssuerPlainHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect/models" {
			http.Redirect(w, r, "http://outside.invalid/", http.StatusFound)
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}}
	entry := config.ProviderEntry{Name: "test", BaseURL: srv.URL, TLSIssuerAllow: []string{"issuer"}}
	if err := NewHTTPProviderFromConfig(entry).Available(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{srv.URL + "/redirect", "http://outside.invalid"} {
		entry.BaseURL = url
		assertIssuerRefused(t, NewHTTPProviderFromConfig(entry).WithHTTPClient(client).Available(t.Context()), "HTTP")
	}
}

func testTransport(t *testing.T, client *http.Client) *http.Transport {
	t.Helper()
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T", client.Transport)
	}
	return tr
}
