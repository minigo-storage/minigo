package api

import (
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestConsoleTransportVerifiesTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "verified")
	}))
	defer server.Close()
	// Each trust policy needs a fresh handshake, even when the URL is unchanged.
	get := func(roots *x509.CertPool, serverName string) error {
		transport := GlobalTransport.Clone()
		defer transport.CloseIdleConnections()
		transport.TLSClientConfig.RootCAs = roots
		transport.TLSClientConfig.ServerName = serverName
		client := &http.Client{Transport: transport}
		response, err := client.Get(server.URL)
		if err != nil {
			return err
		}
		return response.Body.Close()
	}

	var unknown x509.UnknownAuthorityError
	if err := get(x509.NewCertPool(), ""); !errors.As(err, &unknown) {
		t.Fatalf("untrusted certificate: expected unknown authority, got %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	if err := get(roots, ""); err != nil {
		t.Fatalf("configured CA should be trusted: %v", err)
	}
	var mismatch x509.HostnameError
	if err := get(roots, "wrong-host.example"); !errors.As(err, &mismatch) {
		t.Fatalf("wrong hostname: expected hostname mismatch, got %v", err)
	}
}
