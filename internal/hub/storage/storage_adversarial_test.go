package storage_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/hub/storage"
)

func TestS3Backend_SigV4PathQueryExpiryEdgeCases(t *testing.T) {
	fixedNow := time.Date(2026, 12, 8, 23, 59, 59, 0, time.UTC)
	b, err := storage.NewS3Backend(storage.S3Config{
		Endpoint:        "https://storage.example.com/custom-prefix/",
		Region:          "eu-central-1",
		Bucket:          "mesh.bucket",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "Secret+Key/With=SpecialChars",
		ForcePathStyle:  true,
		Now:             func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}

	ctx := context.Background()
	sum := sha256.Sum256([]byte("payload"))
	shaHex := hex.EncodeToString(sum[:])

	// 1. Key containing special RFC3986 characters (+, %, =, &, #, ?, ~, spaces) must be properly
	// percent-encoded in canonical URI and never split into URL query or fragment!
	specialKey := "workspaces/ws-1/blobs/file name+100%=a&b#c?d~e"
	getReq, err := b.PresignGet(ctx, specialKey, "dir/evil\";\r\nname.txt", 7*24*time.Hour)
	if err != nil {
		t.Fatalf("PresignGet special key + max TTL: %v", err)
	}
	u, err := url.Parse(getReq.URL)
	if err != nil {
		t.Fatalf("parse presigned URL: %v", err)
	}
	if u.Fragment != "" {
		t.Fatalf("key '#' leaked into URL fragment: %q", u.Fragment)
	}
	if !strings.HasPrefix(u.EscapedPath(), "/custom-prefix/mesh.bucket/workspaces/ws-1/blobs/") {
		t.Fatalf("unexpected escaped path %q", u.EscapedPath())
	}
	if strings.Contains(u.RawQuery, "b#c") || strings.Contains(u.RawQuery, "d~e") {
		t.Fatalf("object key leaked into query string: %q", u.RawQuery)
	}
	if u.Query().Get("X-Amz-Expires") != "604800" {
		t.Fatalf("expected X-Amz-Expires=604800 for 7d max TTL, got %q", u.Query().Get("X-Amz-Expires"))
	}
	disp := u.Query().Get("response-content-disposition")
	if strings.ContainsAny(disp, "\r\n") || strings.Contains(disp, "../") || strings.Contains(disp, "dir/") {
		t.Fatalf("unsanitized filename in response-content-disposition: %q", disp)
	}

	// 2. Expiry boundaries: 0, negative, >7d must be rejected; sub-second (<1s) must NOT produce X-Amz-Expires=0!
	for _, badTTL := range []time.Duration{
		0,
		-time.Second,
		500 * time.Millisecond,
		7*24*time.Hour + time.Second,
	} {
		if req, err := b.PresignPut(ctx, "workspaces/ws-1/blobs/"+shaHex, 7, shaHex, "text/plain", badTTL); err == nil {
			t.Fatalf("PresignPut accepted invalid TTL %s (produced URL %s)", badTTL, req.URL)
		}
		if req, err := b.PresignGet(ctx, "workspaces/ws-1/blobs/"+shaHex, "f.txt", badTTL); err == nil {
			t.Fatalf("PresignGet accepted invalid TTL %s (produced URL %s)", badTTL, req.URL)
		}
	}

	// 3. Invalid object keys (path traversal, slashes, backslash, NUL) rejected in S3Backend too.
	for _, badKey := range []string{
		"",
		"../secret",
		"workspaces/ws-1/../../secret",
		"/leading/slash",
		"trailing/slash/",
		"workspaces/./blobs/a",
		"workspaces\\ws-1\\a",
		"workspaces/ws-1/a\x00b",
	} {
		if _, err := b.PresignPut(ctx, badKey, 1, shaHex, "", time.Minute); err == nil {
			t.Fatalf("PresignPut accepted bad key %q", badKey)
		}
		if _, err := b.PresignGet(ctx, badKey, "a.txt", time.Minute); err == nil {
			t.Fatalf("PresignGet accepted bad key %q", badKey)
		}
		if _, err := b.HeadObject(ctx, badKey); err == nil {
			t.Fatalf("HeadObject accepted bad key %q", badKey)
		}
		if err := b.DeleteObject(ctx, badKey); err == nil {
			t.Fatalf("DeleteObject accepted bad key %q", badKey)
		}
	}
}

func TestLocalBackend_HTTPTraversalAndOversizedBodyAdversarial(t *testing.T) {
	now := time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC)
	rootDir := t.TempDir()
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	lb, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       rootDir,
		BaseURL:       srv.URL,
		SigningSecret: []byte("adversarial-local-signing-secret-32b"),
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewLocalBackend: %v", err)
	}
	handler = lb

	// HTTP query-level path traversal variants must be rejected with 400 Bad Request before file open.
	traversalURLs := []string{
		srv.URL + "/objects?op=get&key=../etc/passwd&exp=9999999999&sig=00",
		srv.URL + "/objects?op=get&key=..%2F..%2Fetc%2Fpasswd&exp=9999999999&sig=00",
		srv.URL + "/objects?op=get&key=workspaces%2Fws-1%2F..%2F..%2Fetc%2Fpasswd&exp=9999999999&sig=00",
		srv.URL + "/objects?op=get&key=%2e%2e%2fsecret&exp=9999999999&sig=00",
		srv.URL + "/objects?op=get&key=/etc/passwd&exp=9999999999&sig=00",
		srv.URL + "/objects?op=get&key=workspaces%5Cws-1%5C..%5Csecret&exp=9999999999&sig=00",
		srv.URL + "/objects?op=put&key=../pwn.txt&exp=9999999999&len=3&sig=00",
	}
	for _, u := range traversalURLs {
		method := http.MethodGet
		if strings.Contains(u, "op=put") {
			method = http.MethodPut
		}
		req, _ := http.NewRequest(method, u, strings.NewReader("pwn"))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("HTTP %s %s: %v", method, u, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 400/403 for traversal URL %s, got %d", u, resp.StatusCode)
		}
	}

	// Chunked upload exceeding signed Content-Length must be rejected with 400 Bad Request.
	payload := []byte("hello")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])
	key := "workspaces/ws-1/blobs/" + shaHex
	putReq, err := lb.PresignPut(context.Background(), key, int64(len(payload)), shaHex, "text/plain", 5*time.Minute)
	if err != nil {
		t.Fatalf("PresignPut: %v", err)
	}

	oversized := bytes.NewReader([]byte("hello-extra-bytes"))
	httpReq, _ := http.NewRequest(http.MethodPut, putReq.URL, oversized)
	httpReq.ContentLength = -1 // force chunked / unknown Content-Length to hit LimitReader path
	httpReq.Header.Set("Content-Type", "text/plain")
	resp, err := srv.Client().Do(httpReq)
	if err != nil {
		t.Fatalf("oversized PUT: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for oversized chunked PUT, got %d", resp.StatusCode)
	}
}
