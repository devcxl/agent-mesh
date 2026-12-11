package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestControlPlaneHTTPTransportEnablesCleartextHTTP2(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = protocols
	srv.Start()
	defer srv.Close()

	client := &http.Client{Transport: controlPlaneHTTPTransport(srv.URL)}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET h2c server: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if got := strings.TrimSpace(string(body)); got != "HTTP/2.0" {
		t.Fatalf("control-plane transport negotiated %q, want HTTP/2.0", got)
	}
}

func TestControlPlaneHTTPTransportKeepsDefaultForHTTPS(t *testing.T) {
	if tr := controlPlaneHTTPTransport("https://hub.example.invalid"); tr != nil {
		t.Fatal("HTTPS control-plane transport must return nil so the default TLS/ALPN transport is used")
	}
	if tr := controlPlaneHTTPTransport(""); tr != nil {
		t.Fatal("empty Hub URL must return nil so the default transport is used")
	}
}
