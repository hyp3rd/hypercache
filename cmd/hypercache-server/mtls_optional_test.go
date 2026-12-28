package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/httpauth"
)

// The mode is read from the environment, defaults to requiring a client
// certificate, and anything else than the two modes stops the node.
func TestLoadConfig_APITLSClientAuth(t *testing.T) {
	t.Setenv(httpauth.EnvAuthConfig, "")
	t.Setenv(httpauth.EnvAuthToken, "")

	cases := []struct {
		value string
		want  tls.ClientAuthType
	}{
		{"", tls.RequireAndVerifyClientCert},
		{"require", tls.RequireAndVerifyClientCert},
		{" Optional ", tls.VerifyClientCertIfGiven},
	}

	for _, tc := range cases {
		t.Setenv("HYPERCACHE_API_TLS_CLIENT_AUTH", tc.value)

		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("%q: %v", tc.value, err)
		}

		if cfg.APITLSClientAuth != tc.want {
			t.Fatalf("%q: client auth %v, want %v", tc.value, cfg.APITLSClientAuth, tc.want)
		}
	}

	t.Setenv("HYPERCACHE_API_TLS_CLIENT_AUTH", "sometimes")

	_, err := loadConfig()
	if !errors.Is(err, errBadClientAuth) {
		t.Fatalf("an unknown mode: %v, want %v", err, errBadClientAuth)
	}
}

// With a client CA, the listener used to refuse every connection that
// did not bring a certificate, which locked out the callers that
// authenticate with a token. In the optional mode a certificate is
// verified when one is presented and the other callers get through the
// handshake, to be authenticated by what they send next.
//
//nolint:paralleltest // real listeners owned by this test
func TestMTLS_E2E_OptionalClientCertificates(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real listeners; skip with -short")
	}

	const token = "optional-mtls-bearer-token"

	dir := t.TempDir()
	ca := issueCert(t, "test-ca", true, nil, nil)
	server := issueCert(t, "test-server", false, ca, []string{"127.0.0.1"})
	withCert := issueCert(t, "cert-client", false, ca, nil)

	base := envConfig{
		APIAddr:    "127.0.0.1:0",
		NodeID:     "mtls-optional-node",
		APITLSCert: writePEM(t, dir, "server.crt", server.pemCert),
		APITLSKey:  writePEM(t, dir, "server.key", server.pemKey),
		APITLSCA:   writePEM(t, dir, "ca.pem", ca.pemCert),
		AuthPolicy: httpauth.Policy{
			CertIdentities: []httpauth.CertIdentity{{SubjectCN: "cert-client", Scopes: []httpauth.Scope{httpauth.ScopeRead}}},
			Tokens:         []httpauth.TokenIdentity{{ID: "token-client", Token: token, Scopes: []httpauth.Scope{httpauth.ScopeRead}}},
		},
	}

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)

	noCert := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, ServerName: "127.0.0.1"}
	certTLS := buildClientTLS(t, ca.cert, withCert.der, withCert.key)

	optional := base

	optional.APITLSClientAuth = tls.VerifyClientCertIfGiven

	addr, app := startTLSServer(t, optional, newE2ECacheNode(t))
	t.Cleanup(func() { _ = app.ShutdownWithContext(context.Background()) })

	target := "https://" + addr + "/v1/owners/k"

	status, err := tlsGet(t, target, noCert, "Bearer "+token)
	if err != nil || status != http.StatusOK {
		t.Fatalf("optional mode, token and no certificate: status %d, err %v, want 200", status, err)
	}

	status, err = tlsGet(t, target, certTLS, "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("optional mode, certificate: status %d, err %v, want 200", status, err)
	}

	status, err = tlsGet(t, target, noCert, "")
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("optional mode, no credential at all: status %d, err %v, want 401", status, err)
	}

	required := base

	required.APITLSClientAuth = tls.RequireAndVerifyClientCert

	addr, strict := startTLSServer(t, required, newE2ECacheNode(t))
	t.Cleanup(func() { _ = strict.ShutdownWithContext(context.Background()) })

	status, err = tlsGet(t, "https://"+addr+"/v1/owners/k", noCert, "Bearer "+token)
	if err == nil {
		t.Fatalf("required mode let a caller without a certificate through the handshake: status %d", status)
	}
}

// tlsGet issues a GET with the given TLS configuration and Authorization
// header. A failed handshake is returned as an error.
func tlsGet(t *testing.T, target string, tlsCfg *tls.Config, authorization string) (int, error) {
	t.Helper()

	transport := &http.Transport{TLSClientConfig: tlsCfg}
	defer transport.CloseIdleConnections()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}

	resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, fmt.Errorf("get %s: %w", target, err)
	}

	_ = resp.Body.Close()

	return resp.StatusCode, nil
}
