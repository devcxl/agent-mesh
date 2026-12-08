package sandbox

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestAllowlistProxy_AdversarialSSRFEdgeCases(t *testing.T) {
	proxy := NewAllowlistProxy([]string{
		"proxy.golang.org",
		"*.example.com",
	})
	proxy.Resolver = &fakeResolver{
		records: map[string][]net.IPAddr{
			"proxy.golang.org":          {{IP: net.ParseIP("142.250.1.1")}},
			"mixed-wg.example.com":      {{IP: net.ParseIP("142.250.1.1")}, {IP: net.ParseIP("10.66.0.1")}},
			"mixed-cgnat.example.com":   {{IP: net.ParseIP("142.250.1.1")}, {IP: net.ParseIP("100.64.0.1")}},
			"mixed-meta.example.com":    {{IP: net.ParseIP("142.250.1.1")}, {IP: net.ParseIP("169.254.169.254")}},
			"mapped-wg.example.com":     {{IP: net.ParseIP("::ffff:10.66.0.1")}},
			"mapped-loop.example.com":   {{IP: net.ParseIP("::ffff:127.0.0.1")}},
			"zero-ip.example.com":       {{IP: net.ParseIP("0.0.0.0")}},
		},
	}

	// Verify bare IP literals, bracketed IPv6 without port, hex-mapped IPv4-in-IPv6, and SSRF targets.
	connectTargets := []string{
		"0.0.0.0",
		"0.0.0.0:80",
		"0.0.0.0:7443",
		"127.0.0.1",
		"127.0.0.1:80",
		"127.0.0.1:7443",
		"[::1]",
		"[::1]:80",
		"[::1]:7443",
		"::1",
		"[::ffff:10.66.0.1]",
		"[::ffff:10.66.0.1]:7443",
		"[::ffff:0a42:0001]:7443",
		"::ffff:10.66.0.1",
		"10.66.0.1:7443",
		"10.66.0.1",
		"169.254.169.254",
		"169.254.169.254:80",
		"100.64.0.1",
		"100.64.0.1:443",
		"100.127.255.254:443",
		"mixed-wg.example.com:7443",
		"mixed-cgnat.example.com:443",
		"mixed-meta.example.com:80",
		"mapped-wg.example.com:7443",
		"mapped-loop.example.com:80",
		"zero-ip.example.com:80",
		"proxy.golang.org..:443",
		"example.com:443",
	}
	for _, target := range connectTargets {
		t.Run("CONNECT_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodConnect, "http://"+target, nil)
			req.Host = target
			rec := httptest.NewRecorder()
			proxy.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 Forbidden for CONNECT %q, got %d (%s)", target, rec.Code, rec.Body.String())
			}
		})
	}

	httpURLs := []string{
		"http://0.0.0.0:7443/",
		"http://127.0.0.1/",
		"http://[::1]/",
		"http://[::ffff:10.66.0.1]:7443/",
		"http://10.66.0.1:7443/hub.v1.VaultService/ListSecretsMetadata",
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
		"http://100.64.0.1/",
		"http://proxy.golang.org@127.0.0.1:80/",
		"http://proxy.golang.org@10.66.0.1:7443/",
		"file:///etc/passwd",
		"ftp://proxy.golang.org/file",
		"http:///path",
	}
	for _, rawURL := range httpURLs {
		t.Run("HTTP_"+rawURL, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, rawURL, nil)
			rec := httptest.NewRecorder()
			proxy.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 403/400 for %q, got %d (%s)", rawURL, rec.Code, rec.Body.String())
			}
			if rec.Code == http.StatusOK {
				t.Fatalf("unexpected 200 OK for SSRF URL %q", rawURL)
			}
		})
	}

	// Verify IsBlockedIP directly for edge addresses.
	for _, rawIP := range []string{
		"0.0.0.0",
		"0.255.255.254",
		"127.0.0.1",
		"::1",
		"::ffff:10.66.0.1",
		"::ffff:0a42:0001",
		"10.66.0.1",
		"169.254.169.254",
		"100.64.0.1",
		"100.127.255.254",
	} {
		addr := netip.MustParseAddr(rawIP)
		if !IsBlockedIP(addr) {
			t.Fatalf("expected IsBlockedIP(%s) == true", rawIP)
		}
	}
}

func TestBuildSanitizedEnv_StripsOpenAIAndAWSSecrets(t *testing.T) {
	sensitiveVars := map[string]string{
		"OPENAI_API_KEY":        "sk-proj-host-openai-secret-12345",
		"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYHOSTKEY",
		"AWS_ACCESS_KEY_ID":     "AKIAIOSFODNN7HOSTKEY",
		"ANTHROPIC_API_KEY":     "sk-ant-api03-host-secret",
		"AGENT_MESH_VAULT_KEK":  "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"DATABASE_URL":          "postgres://user:secret@localhost:5432/agent_mesh",
	}
	for k, v := range sensitiveVars {
		t.Setenv(k, v)
	}

	env := BuildSanitizedEnv(Config{
		WorktreeDir: "/tmp/wt",
	}, CommandSpec{
		Command: "env",
	})

	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if _, isSensitive := sensitiveVars[name]; isSensitive {
			t.Fatalf("host sensitive env var %q leaked into BuildSanitizedEnv: %s", name, kv)
		}
	}
}
