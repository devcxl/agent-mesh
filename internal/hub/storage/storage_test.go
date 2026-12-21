package storage_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/storage"
)

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestObjectKeyIsolation(t *testing.T) {
	ws1 := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	ws2 := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	digest := strings.Repeat("ab", 32)

	k1 := storage.ObjectKey(ws1, digest)
	k2 := storage.ObjectKey(ws2, digest)
	if k1 != "workspaces/11111111-1111-1111-1111-111111111111/blobs/"+digest {
		t.Fatalf("unexpected key1: %q", k1)
	}
	if k1 == k2 {
		t.Fatalf("expected workspace-isolated keys, both were %q", k1)
	}
}

func TestS3BackendSigV4DeterminismAndHeaders(t *testing.T) {
	fixedNow := time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC)
	payload := []byte("hello agent-mesh s3")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])
	shaB64 := base64.StdEncoding.EncodeToString(sum[:])

	b, err := storage.NewS3Backend(storage.S3Config{
		Endpoint:        "https://s3.us-east-1.amazonaws.com",
		Region:          "us-east-1",
		Bucket:          "mesh-artifacts",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		ForcePathStyle:  true,
		Now:             func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}

	ctx := context.Background()
	key := "workspaces/ws-1/blobs/" + shaHex

	put1, err := b.PresignPut(ctx, key, int64(len(payload)), shaHex, "application/octet-stream", 15*time.Minute)
	if err != nil {
		t.Fatalf("PresignPut 1: %v", err)
	}
	put2, err := b.PresignPut(ctx, key, int64(len(payload)), shaHex, "application/octet-stream", 15*time.Minute)
	if err != nil {
		t.Fatalf("PresignPut 2: %v", err)
	}
	if put1.URL != put2.URL {
		t.Fatalf("expected deterministic SigV4 presigned URL:\n1: %s\n2: %s", put1.URL, put2.URL)
	}
	if put1.Method != http.MethodPut {
		t.Fatalf("got method %q, want PUT", put1.Method)
	}
	if put1.Headers["x-amz-checksum-sha256"] != shaB64 {
		t.Fatalf("got checksum header %q, want %q", put1.Headers["x-amz-checksum-sha256"], shaB64)
	}
	if put1.Headers["Content-Length"] != "19" {
		t.Fatalf("got Content-Length header %q, want 19", put1.Headers["Content-Length"])
	}

	u, err := url.Parse(put1.URL)
	if err != nil {
		t.Fatalf("parse presigned url: %v", err)
	}
	q := u.Query()
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		t.Fatalf("unexpected algorithm %q", q.Get("X-Amz-Algorithm"))
	}
	if q.Get("X-Amz-Credential") != "AKIAIOSFODNN7EXAMPLE/20261208/us-east-1/s3/aws4_request" {
		t.Fatalf("unexpected credential %q", q.Get("X-Amz-Credential"))
	}
	if q.Get("X-Amz-Date") != "20261208T060000Z" {
		t.Fatalf("unexpected date %q", q.Get("X-Amz-Date"))
	}
	if q.Get("X-Amz-Expires") != "900" {
		t.Fatalf("unexpected expires %q", q.Get("X-Amz-Expires"))
	}
	if q.Get("X-Amz-SignedHeaders") != "content-length;content-type;host;x-amz-checksum-sha256" {
		t.Fatalf("unexpected signed headers %q", q.Get("X-Amz-SignedHeaders"))
	}
	if len(q.Get("X-Amz-Signature")) != 64 {
		t.Fatalf("expected 64-char hex signature, got %q", q.Get("X-Amz-Signature"))
	}

	getReq, err := b.PresignGet(ctx, key, "report final.txt", 10*time.Minute)
	if err != nil {
		t.Fatalf("PresignGet: %v", err)
	}
	getU, err := url.Parse(getReq.URL)
	if err != nil {
		t.Fatalf("parse get url: %v", err)
	}
	if got := getU.Query().Get("response-content-disposition"); !strings.Contains(got, "attachment") || !strings.Contains(got, "report final.txt") {
		t.Fatalf("unexpected response-content-disposition %q", got)
	}
	if getU.Query().Get("X-Amz-SignedHeaders") != "host" {
		t.Fatalf("unexpected GET signed headers %q", getU.Query().Get("X-Amz-SignedHeaders"))
	}

	// Verify virtual-hosted style + STS session token.
	vhBackend, err := storage.NewS3Backend(storage.S3Config{
		Endpoint:        "https://s3.us-east-1.amazonaws.com",
		Region:          "us-east-1",
		Bucket:          "mesh-bucket",
		AccessKeyID:     "AKIA",
		SecretAccessKey: "SECRET",
		SessionToken:    "TOKEN123",
		ForcePathStyle:  false,
		BackendType:     "r2",
		Now:             func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewS3Backend virtual-hosted: %v", err)
	}
	if vhBackend.BackendName() != "r2" {
		t.Fatalf("BackendName = %q, want r2", vhBackend.BackendName())
	}
	vhGet, err := vhBackend.PresignGet(ctx, key, "", 5*time.Minute)
	if err != nil {
		t.Fatalf("vh PresignGet: %v", err)
	}
	vhU, _ := url.Parse(vhGet.URL)
	if vhU.Host != "mesh-bucket.s3.us-east-1.amazonaws.com" {
		t.Fatalf("unexpected virtual-hosted host %q", vhU.Host)
	}
	if vhU.Query().Get("X-Amz-Security-Token") != "TOKEN123" {
		t.Fatalf("missing X-Amz-Security-Token")
	}
}

func TestS3BackendHeadAndDeleteHTTP(t *testing.T) {
	payload := []byte("s3-head-delete-check")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])
	shaB64 := base64.StdEncoding.EncodeToString(sum[:])

	var mu sync.Mutex
	objects := map[string][]byte{
		"/mesh/workspaces/ws1/blobs/" + shaHex: payload,
	}
	var seenMethods []string
	var seenAuth []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seenMethods = append(seenMethods, r.Method)
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))

		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=MINIOKEY/") {
			http.Error(w, "missing sigv4 auth", http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Amz-Content-Sha256") == "" || r.Header.Get("X-Amz-Date") == "" {
			http.Error(w, "missing x-amz headers", http.StatusBadRequest)
			return
		}

		switch r.Method {
		case http.MethodHead:
			if r.Header.Get("X-Amz-Checksum-Mode") != "ENABLED" {
				http.Error(w, "missing checksum mode", http.StatusBadRequest)
				return
			}
			data, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("x-amz-checksum-sha256", shaB64)
			w.Header().Set("ETag", `"deadbeef"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			delete(objects, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	b, err := storage.NewS3Backend(storage.S3Config{
		Endpoint:        srv.URL,
		Region:          "us-east-1",
		Bucket:          "mesh",
		AccessKeyID:     "MINIOKEY",
		SecretAccessKey: "MINIOSECRET",
		ForcePathStyle:  true,
		BackendType:     "minio",
		HTTPClient:      srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}

	ctx := context.Background()
	key := "workspaces/ws1/blobs/" + shaHex
	meta, err := b.HeadObject(ctx, key)
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if meta.SizeBytes != int64(len(payload)) || meta.SHA256Hex != shaHex || meta.ETag != "deadbeef" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	if err := b.DeleteObject(ctx, key); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if _, err := b.HeadObject(ctx, key); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("expected ErrObjectNotFound after delete, got %v", err)
	}
	// Idempotent second delete.
	if err := b.DeleteObject(ctx, key); err != nil {
		t.Fatalf("idempotent DeleteObject: %v", err)
	}
	if len(seenMethods) != 4 || seenMethods[0] != http.MethodHead || seenMethods[1] != http.MethodDelete {
		t.Fatalf("unexpected HTTP methods sequence: %v", seenMethods)
	}
}

func TestLocalBackendLifecycleAndSecurity(t *testing.T) {
	now := time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	curNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	rootDir := t.TempDir()
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	lb, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       rootDir,
		BaseURL:       srv.URL,
		SigningSecret: []byte("local-test-signing-secret-32bytes!!"),
		Now:           curNow,
	})
	if err != nil {
		t.Fatalf("NewLocalBackend: %v", err)
	}
	handler = lb

	ctx := context.Background()
	payload := []byte("local blob payload 1234567890")
	shaHex := sha256HexBytes(payload)
	key := "workspaces/ws-1/blobs/" + shaHex

	// Path traversal rejection across all operations.
	badKeys := []string{
		"",
		"../etc/passwd",
		"workspaces/../../etc/passwd",
		"/etc/passwd",
		"workspaces/ws-1/",
		"workspaces\\ws-1\\blob",
		"workspaces/./blob",
		"workspaces/ws-1/blob\x00evil",
	}
	for _, bad := range badKeys {
		if _, err := lb.PresignPut(ctx, bad, 10, shaHex, "text/plain", time.Minute); err == nil {
			t.Fatalf("PresignPut accepted traversal/invalid key %q", bad)
		}
		if _, err := lb.PresignGet(ctx, bad, "f.txt", time.Minute); err == nil {
			t.Fatalf("PresignGet accepted traversal/invalid key %q", bad)
		}
		if _, err := lb.HeadObject(ctx, bad); err == nil {
			t.Fatalf("HeadObject accepted traversal/invalid key %q", bad)
		}
		if err := lb.DeleteObject(ctx, bad); err == nil {
			t.Fatalf("DeleteObject accepted traversal/invalid key %q", bad)
		}
	}

	// Symlink escape rejection.
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	symlinkKey := "workspaces/ws-1/blobs/symlink-escape"
	if err := os.MkdirAll(filepath.Join(rootDir, "workspaces/ws-1/blobs"), 0o750); err != nil {
		t.Fatalf("mkdir symlink parent: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(rootDir, filepath.FromSlash(symlinkKey))); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	if _, err := lb.HeadObject(ctx, symlinkKey); err == nil {
		t.Fatalf("expected HeadObject to reject symlink escaping rootDir")
	}

	// Valid PUT flow.
	putReq, err := lb.PresignPut(ctx, key, int64(len(payload)), shaHex, "text/plain", 5*time.Minute)
	if err != nil {
		t.Fatalf("PresignPut: %v", err)
	}

	// Tampered signature rejected.
	tamperedURL := putReq.URL + "00"
	httpReq, _ := http.NewRequest(http.MethodPut, tamperedURL, bytes.NewReader(payload))
	httpReq.Header.Set("Content-Type", "text/plain")
	resp, err := srv.Client().Do(httpReq)
	if err != nil {
		t.Fatalf("tampered PUT: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for tampered sig, got %d", resp.StatusCode)
	}

	// Mismatched content rejected.
	wrongPayload := bytes.Repeat([]byte("x"), len(payload))
	httpReq, _ = http.NewRequest(http.MethodPut, putReq.URL, bytes.NewReader(wrongPayload))
	httpReq.Header.Set("Content-Type", "text/plain")
	resp, err = srv.Client().Do(httpReq)
	if err != nil {
		t.Fatalf("wrong-sha PUT: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for sha256 mismatch, got %d", resp.StatusCode)
	}

	// Valid PUT succeeds.
	httpReq, _ = http.NewRequest(http.MethodPut, putReq.URL, bytes.NewReader(payload))
	httpReq.Header.Set("Content-Type", "text/plain")
	resp, err = srv.Client().Do(httpReq)
	if err != nil {
		t.Fatalf("valid PUT: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid PUT, got %d", resp.StatusCode)
	}

	meta, err := lb.HeadObject(ctx, key)
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if meta.SizeBytes != int64(len(payload)) || meta.SHA256Hex != shaHex {
		t.Fatalf("unexpected HeadObject meta: %+v", meta)
	}

	// GET flow.
	getReq, err := lb.PresignGet(ctx, key, "hello.txt", 5*time.Minute)
	if err != nil {
		t.Fatalf("PresignGet: %v", err)
	}
	getResp, err := srv.Client().Get(getReq.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	gotBody, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", getResp.StatusCode)
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("GET body mismatch: got %q, want %q", gotBody, payload)
	}
	if !strings.Contains(getResp.Header.Get("Content-Disposition"), "hello.txt") {
		t.Fatalf("missing Content-Disposition filename, got %q", getResp.Header.Get("Content-Disposition"))
	}
	if getResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing X-Content-Type-Options=nosniff")
	}

	// Expired URL rejected.
	advance(6 * time.Minute)
	expResp, err := srv.Client().Get(getReq.URL)
	if err != nil {
		t.Fatalf("expired GET: %v", err)
	}
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for expired URL, got %d", expResp.StatusCode)
	}

	// Delete + verify gone.
	if err := lb.DeleteObject(ctx, key); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if _, err := lb.HeadObject(ctx, key); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("expected ErrObjectNotFound after delete, got %v", err)
	}

	// Zero-byte object upload works cleanly.
	emptySHA := sha256HexBytes(nil)
	emptyKey := "workspaces/ws-1/blobs/" + emptySHA
	emptyPut, err := lb.PresignPut(ctx, emptyKey, 0, emptySHA, "application/octet-stream", 5*time.Minute)
	if err != nil {
		t.Fatalf("empty PresignPut: %v", err)
	}
	emptyReq, _ := http.NewRequest(http.MethodPut, emptyPut.URL, http.NoBody)
	emptyReq.Header.Set("Content-Type", "application/octet-stream")
	emptyResp, err := srv.Client().Do(emptyReq)
	if err != nil {
		t.Fatalf("empty PUT: %v", err)
	}
	_ = emptyResp.Body.Close()
	if emptyResp.StatusCode != http.StatusOK {
		t.Fatalf("empty PUT status = %d", emptyResp.StatusCode)
	}
	emptyMeta, err := lb.HeadObject(ctx, emptyKey)
	if err != nil || emptyMeta.SizeBytes != 0 || emptyMeta.SHA256Hex != emptySHA {
		t.Fatalf("empty HeadObject = %+v, err=%v", emptyMeta, err)
	}
}

func TestConfigAndServiceValidation(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	otherWS := uuid.New()
	userID := uuid.New()
	validSHA := sha256HexBytes([]byte("validation-test"))

	if _, err := storage.NewService(storage.ServiceConfig{}); err == nil {
		t.Fatal("expected NewService to reject nil pool")
	}
	if _, err := storage.NewGarbageCollector(storage.GCConfig{}); err == nil {
		t.Fatal("expected NewGarbageCollector to reject nil pool")
	}
	if _, err := storage.NewS3Backend(storage.S3Config{}); err == nil {
		t.Fatal("expected NewS3Backend to reject empty config")
	}
	if _, err := storage.NewLocalBackend(storage.LocalConfig{}); err == nil {
		t.Fatal("expected NewLocalBackend to reject empty config")
	}

	lb, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       t.TempDir(),
		BaseURL:       "http://127.0.0.1:8080",
		SigningSecret: []byte("validation-secret-key-123456"),
	})
	if err != nil {
		t.Fatalf("NewLocalBackend: %v", err)
	}

	// Dummy non-nil pool (only used for pre-DB validation checks).
	svc, err := storage.NewService(storage.ServiceConfig{
		Pool:           &pgxpool.Pool{},
		Backend:        lb,
		MaxUploadBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Missing scope -> Unauthenticated.
	if _, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId: wsID.String(),
		Filename:    "a.txt",
		SizeBytes:   10,
		Sha256:      validSHA,
		Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}

	scopedCtx := auth.WithScope(ctx, db.Scope{UserID: &userID, WorkspaceID: &wsID})

	cases := []struct {
		name string
		req  *hubv1.CreateUploadURLRequest
		code connect.Code
	}{
		{
			name: "workspace mismatch",
			req: &hubv1.CreateUploadURLRequest{
				WorkspaceId: otherWS.String(),
				Filename:    "a.txt",
				SizeBytes:   10,
				Sha256:      validSHA,
				Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
			},
			code: connect.CodePermissionDenied,
		},
		{
			name: "bad filename traversal",
			req: &hubv1.CreateUploadURLRequest{
				WorkspaceId: wsID.String(),
				Filename:    "../secret.txt",
				SizeBytes:   10,
				Sha256:      validSHA,
				Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
			},
			code: connect.CodeInvalidArgument,
		},
		{
			name: "oversized upload",
			req: &hubv1.CreateUploadURLRequest{
				WorkspaceId: wsID.String(),
				Filename:    "big.bin",
				SizeBytes:   2048,
				Sha256:      validSHA,
				Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
			},
			code: connect.CodeInvalidArgument,
		},
		{
			name: "bad sha256",
			req: &hubv1.CreateUploadURLRequest{
				WorkspaceId: wsID.String(),
				Filename:    "a.txt",
				SizeBytes:   10,
				Sha256:      "not-hex",
				Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
			},
			code: connect.CodeInvalidArgument,
		},
		{
			name: "unspecified kind",
			req: &hubv1.CreateUploadURLRequest{
				WorkspaceId: wsID.String(),
				Filename:    "a.txt",
				SizeBytes:   10,
				Sha256:      validSHA,
				Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_UNSPECIFIED,
			},
			code: connect.CodeInvalidArgument,
		},
		{
			name: "invalid metadata json",
			req: &hubv1.CreateUploadURLRequest{
				WorkspaceId:  wsID.String(),
				Filename:     "a.txt",
				SizeBytes:    10,
				Sha256:       validSHA,
				Kind:         hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
				MetadataJson: "{not-json",
			},
			code: connect.CodeInvalidArgument,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.CreateUploadURL(scopedCtx, connect.NewRequest(tc.req))
			if connect.CodeOf(err) != tc.code {
				t.Fatalf("got code %v (%v), want %v", connect.CodeOf(err), err, tc.code)
			}
		})
	}

	if _, err := svc.ConfirmUpload(scopedCtx, connect.NewRequest(&hubv1.ConfirmUploadRequest{
		WorkspaceId:  wsID.String(),
		AttachmentId: "bad-uuid",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ConfirmUpload bad uuid: got %v", err)
	}

	if _, err := svc.CreateDownloadURL(scopedCtx, connect.NewRequest(&hubv1.CreateDownloadURLRequest{
		WorkspaceId:  wsID.String(),
		AttachmentId: "bad-uuid",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("CreateDownloadURL bad uuid: got %v", err)
	}
}

type integrationFixtures struct {
	aliceID uuid.UUID
	bobID   uuid.UUID
	carolID uuid.UUID
	wsAID   uuid.UUID
	wsBID   uuid.UUID
	execDev uuid.UUID
	roDev   uuid.UUID
}

func seedIntegrationFixtures(t *testing.T, sysPool *pgxpool.Pool) integrationFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := integrationFixtures{
		aliceID: uuid.New(),
		bobID:   uuid.New(),
		carolID: uuid.New(),
		wsAID:   uuid.New(),
		wsBID:   uuid.New(),
		execDev: uuid.New(),
		roDev:   uuid.New(),
	}

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $4, 'Alice', 'owner'),
				($2, $5, 'Bob', 'member'),
				($3, $6, 'Carol', 'member')`,
			f.aliceID, f.bobID, f.carolID,
			"alice-"+f.aliceID.String()+"@example.invalid",
			"bob-"+f.bobID.String()+"@example.invalid",
			"carol-"+f.carolID.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'storage-ws-a', $3, 'team'),
				($2, 'storage-ws-b', $3, 'personal')`,
			f.wsAID, f.wsBID, f.aliceID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $3, 'owner'),
				($1, $4, 'member'),
				($1, $5, 'viewer')`,
			f.wsAID, f.wsBID, f.aliceID, f.bobID, f.carolID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $3, 'exec-dev', 'server_node', $5),
				($2, $4, 'ro-dev', 'desktop', $6)`,
			f.execDev, f.roDev,
			"fp-exec-"+f.execDev.String(),
			"fp-ro-"+f.roDev.String(),
			f.aliceID, f.bobID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $3, 'execute'),
				($2, $3, 'read_only')`,
			f.execDev, f.roDev, f.wsAID,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed integration fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM attachments WHERE workspace_id = ANY($1)`, []uuid.UUID{f.wsAID, f.wsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM storage_objects WHERE workspace_id = ANY($1)`, []uuid.UUID{f.wsAID, f.wsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.wsAID, f.wsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.execDev, f.roDev})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.aliceID, f.bobID, f.carolID})
			return nil
		})
	})

	return f
}

func TestStorageServiceIntegrationWithRLS(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedIntegrationFixtures(t, sysPool)
	ctx := context.Background()

	var mu sync.Mutex
	curTime := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}
	advanceTime := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		curTime = curTime.Add(d)
	}

	var handler http.Handler
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	lb, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       t.TempDir(),
		BaseURL:       httpSrv.URL,
		SigningSecret: []byte("integration-test-secret-key-32bytes"),
		Now:           nowFn,
	})
	if err != nil {
		t.Fatalf("NewLocalBackend: %v", err)
	}
	handler = lb

	// Service uses NOBYPASSRLS appPool!
	svc, err := storage.NewService(storage.ServiceConfig{
		Pool:        appPool,
		Backend:     lb,
		UploadTTL:   10 * time.Minute,
		DownloadTTL: 10 * time.Minute,
		Now:         nowFn,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	bobWsACtx := auth.WithScope(ctx, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID})
	bobWsBCtx := auth.WithScope(ctx, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsBID})
	carolWsACtx := auth.WithScope(ctx, db.Scope{UserID: &f.carolID, WorkspaceID: &f.wsAID})
	roDevWsACtx := auth.WithScope(ctx, db.Scope{DeviceID: &f.roDev, WorkspaceID: &f.wsAID})
	aliceWsBCtx := auth.WithScope(ctx, db.Scope{UserID: &f.aliceID, WorkspaceID: &f.wsBID})

	blob := []byte("shared-artifact-content-for-dedup-and-gc")
	blobSHA := sha256HexBytes(blob)

	t.Run("viewer and read_only device denied CreateUploadURL via FORCE RLS", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{"viewer user Carol", carolWsACtx},
			{"read_only device", roDevWsACtx},
			{"non-member Bob in wsB", bobWsBCtx},
		} {
			t.Run(tc.name, func(t *testing.T) {
				targetWS := f.wsAID
				if tc.name == "non-member Bob in wsB" {
					targetWS = f.wsBID
				}
				_, err := svc.CreateUploadURL(tc.ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
					WorkspaceId: targetWS.String(),
					Filename:    "denied.txt",
					MimeType:    "text/plain",
					SizeBytes:   int64(len(blob)),
					Sha256:      blobSHA,
					Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
				}))
				var cErr *connect.Error
				if !errors.As(err, &cErr) || cErr.Code() != connect.CodePermissionDenied {
					t.Fatalf("expected CodePermissionDenied, got %v", err)
				}
			})
		}
	})

	var att1ID string
	t.Run("full upload, redaction, idempotency, confirm, download", func(t *testing.T) {
		createReq := &hubv1.CreateUploadURLRequest{
			WorkspaceId:    f.wsAID.String(),
			Filename:       "report.txt",
			MimeType:       "text/plain",
			SizeBytes:      int64(len(blob)),
			Sha256:         blobSHA,
			Kind:           hubv1.AttachmentKind_ATTACHMENT_KIND_AGENT_ARTIFACT,
			MetadataJson:   `{"token":"sk-ant-api03-abcdefghijklmnop123456"}`,
			IdempotencyKey: "upload-idem-1",
		}
		res1, err := svc.CreateUploadURL(bobWsACtx, connect.NewRequest(createReq))
		if err != nil {
			t.Fatalf("CreateUploadURL: %v", err)
		}
		if res1.Msg.AlreadyVerified {
			t.Fatalf("expected AlreadyVerified=false on first upload")
		}
		att1ID = res1.Msg.AttachmentId

		// Idempotent retry returns same attachment_id & URL.
		res1Retry, err := svc.CreateUploadURL(bobWsACtx, connect.NewRequest(createReq))
		if err != nil {
			t.Fatalf("CreateUploadURL retry: %v", err)
		}
		if res1Retry.Msg.AttachmentId != att1ID || res1Retry.Msg.UploadUrl != res1.Msg.UploadUrl {
			t.Fatalf("idempotency retry mismatch: got %+v vs %+v", res1Retry.Msg, res1.Msg)
		}

		// ConfirmUpload before physical PUT fails cleanly.
		if _, err := svc.ConfirmUpload(bobWsACtx, connect.NewRequest(&hubv1.ConfirmUploadRequest{
			WorkspaceId:  f.wsAID.String(),
			AttachmentId: att1ID,
		})); err == nil {
			t.Fatalf("expected ConfirmUpload before PUT to fail")
		}

		// Upload blob to presigned local URL.
		putHTTPReq, _ := http.NewRequest(http.MethodPut, res1.Msg.UploadUrl, bytes.NewReader(blob))
		for k, v := range res1.Msg.UploadHeaders {
			if !strings.EqualFold(k, "Content-Length") {
				putHTTPReq.Header.Set(k, v)
			}
		}
		putHTTPResp, err := httpSrv.Client().Do(putHTTPReq)
		if err != nil {
			t.Fatalf("HTTP PUT: %v", err)
		}
		_ = putHTTPResp.Body.Close()
		if putHTTPResp.StatusCode != http.StatusOK {
			t.Fatalf("HTTP PUT status = %d", putHTTPResp.StatusCode)
		}

		// ConfirmUpload succeeds and sets verified + redacts metadata.
		confRes, err := svc.ConfirmUpload(bobWsACtx, connect.NewRequest(&hubv1.ConfirmUploadRequest{
			WorkspaceId:    f.wsAID.String(),
			AttachmentId:   att1ID,
			IdempotencyKey: "confirm-idem-1",
		}))
		if err != nil {
			t.Fatalf("ConfirmUpload: %v", err)
		}
		if confRes.Msg.Attachment.UploadStatus != hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED {
			t.Fatalf("unexpected upload status: %v", confRes.Msg.Attachment.UploadStatus)
		}
		if strings.Contains(confRes.Msg.Attachment.MetadataJson, "sk-ant-api03") ||
			!strings.Contains(confRes.Msg.Attachment.MetadataJson, "[REDACTED]") {
			t.Fatalf("expected redacted metadata, got %q", confRes.Msg.Attachment.MetadataJson)
		}
		wantURI := storage.ObjectKey(f.wsAID, blobSHA)
		if confRes.Msg.Attachment.StorageUri != wantURI {
			t.Fatalf("got storage_uri %q, want %q", confRes.Msg.Attachment.StorageUri, wantURI)
		}

		// Viewer Carol and read_only device CAN download verified attachment in wsA.
		for _, dlCtx := range []context.Context{bobWsACtx, carolWsACtx, roDevWsACtx} {
			dlRes, err := svc.CreateDownloadURL(dlCtx, connect.NewRequest(&hubv1.CreateDownloadURLRequest{
				WorkspaceId:  f.wsAID.String(),
				AttachmentId: att1ID,
			}))
			if err != nil {
				t.Fatalf("CreateDownloadURL: %v", err)
			}
			getResp, err := httpSrv.Client().Get(dlRes.Msg.DownloadUrl)
			if err != nil {
				t.Fatalf("HTTP GET download: %v", err)
			}
			got, _ := io.ReadAll(getResp.Body)
			_ = getResp.Body.Close()
			if !bytes.Equal(got, blob) {
				t.Fatalf("downloaded bytes mismatch")
			}
		}

		// Cross-workspace isolation: Alice in wsB cannot see wsA's attachment.
		_, err = svc.CreateDownloadURL(aliceWsBCtx, connect.NewRequest(&hubv1.CreateDownloadURLRequest{
			WorkspaceId:  f.wsBID.String(),
			AttachmentId: att1ID,
		}))
		var cErr *connect.Error
		if !errors.As(err, &cErr) || cErr.Code() != connect.CodeNotFound {
			t.Fatalf("expected CodeNotFound cross-workspace, got %v", err)
		}

		// Raw tx on appPool without GUCs sees 0 rows in storage_objects and attachments.
		rawTx, err := appPool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin raw tx: %v", err)
		}
		var soCount, attCount int
		_ = rawTx.QueryRow(ctx, `SELECT count(*) FROM storage_objects`).Scan(&soCount)
		_ = rawTx.QueryRow(ctx, `SELECT count(*) FROM attachments`).Scan(&attCount)
		_ = rawTx.Rollback(ctx)
		if soCount != 0 || attCount != 0 {
			t.Fatalf("raw tx without GUCs saw storage_objects=%d attachments=%d, want 0/0", soCount, attCount)
		}
	})

	t.Run("dedup, refcount 2->1->0, workspace isolation, and GC grace/sweep/resurrection", func(t *testing.T) {
		// Upload duplicate in wsA -> fast-path already_verified=true and ref_count=2.
		res2, err := svc.CreateUploadURL(bobWsACtx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
			WorkspaceId: f.wsAID.String(),
			Filename:    "dup.txt",
			MimeType:    "text/plain",
			SizeBytes:   int64(len(blob)),
			Sha256:      blobSHA,
			Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		}))
		if err != nil {
			t.Fatalf("CreateUploadURL dup: %v", err)
		}
		if !res2.Msg.AlreadyVerified {
			t.Fatalf("expected AlreadyVerified=true for duplicate blob in same workspace")
		}
		att2ID := res2.Msg.AttachmentId

		// Upload same SHA-256 to wsB -> must NOT deduplicate across workspaces!
		resWsB, err := svc.CreateUploadURL(aliceWsBCtx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
			WorkspaceId: f.wsBID.String(),
			Filename:    "isolated.txt",
			MimeType:    "text/plain",
			SizeBytes:   int64(len(blob)),
			Sha256:      blobSHA,
			Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		}))
		if err != nil {
			t.Fatalf("CreateUploadURL wsB: %v", err)
		}
		if resWsB.Msg.AlreadyVerified {
			t.Fatalf("cross-workspace deduplication must be forbidden")
		}

		// Verify wsA storage_objects has ref_count=2, gc_status='active'.
		checkObj := func(wantRef int32, wantStatus string) {
			t.Helper()
			var ref int32
			var status string
			if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
				return tx.QueryRow(ctx, `
					SELECT ref_count, gc_status
					FROM storage_objects
					WHERE workspace_id = $1 AND storage_backend = 'local' AND sha256 = $2`,
					f.wsAID, blobSHA,
				).Scan(&ref, &status)
			}); err != nil {
				t.Fatalf("query storage_objects: %v", err)
			}
			if ref != wantRef || status != wantStatus {
				t.Fatalf("got ref_count=%d gc_status=%q, want ref_count=%d gc_status=%q", ref, status, wantRef, wantStatus)
			}
		}
		checkObj(2, "active")

		// Delete 1st attachment -> ref_count=1, still active.
		if err := db.WithScopeTx(ctx, appPool, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID}, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM attachments WHERE id = $1`, uuid.MustParse(att1ID))
			return err
		}); err != nil {
			t.Fatalf("delete att1: %v", err)
		}
		checkObj(1, "active")

		// Delete 2nd attachment -> ref_count=0, transitions to pending_delete.
		if err := db.WithScopeTx(ctx, appPool, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID}, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM attachments WHERE id = $1`, uuid.MustParse(att2ID))
			return err
		}); err != nil {
			t.Fatalf("delete att2: %v", err)
		}
		checkObj(0, "pending_delete")

		// Create an expired pending attachment in wsA (expires_at < nowFn()).
		expiredRes, err := svc.CreateUploadURL(bobWsACtx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
			WorkspaceId: f.wsAID.String(),
			Filename:    "expired.txt",
			MimeType:    "text/plain",
			SizeBytes:   12,
			Sha256:      sha256HexBytes([]byte("expired-data")),
			Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		}))
		if err != nil {
			t.Fatalf("CreateUploadURL for expiry test: %v", err)
		}
		putUploadedBlob(t, httpSrv, expiredRes.Msg, []byte("expired-data"))
		// Force expires_at in DB to past relative to curTime (pending_delete_at stays at DB now(),
		// so GC with large grace period won't delete the storage_object yet).
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE attachments SET expires_at = $2 WHERE id = $1`,
				uuid.MustParse(expiredRes.Msg.AttachmentId), nowFn().Add(-1*time.Minute))
			return err
		}); err != nil {
			t.Fatalf("backdate attachment expires_at: %v", err)
		}

		// Sweep with 1-hour grace: expires pending attachment, preserves pending_delete blob.
		gcGrace, err := storage.NewGarbageCollector(storage.GCConfig{
			Pool:        appPool,
			Backend:     lb,
			GracePeriod: 1 * time.Hour,
			Now:         nowFn,
		})
		if err != nil {
			t.Fatalf("NewGarbageCollector grace: %v", err)
		}
		sweep1, err := gcGrace.SweepOnce(ctx)
		if err != nil {
			t.Fatalf("SweepOnce grace: %v", err)
		}
		if sweep1.ExpiredAttachments != 1 || sweep1.DeletedObjects != 0 {
			t.Fatalf("unexpected grace sweep result: %+v", sweep1)
		}
		if sweep1.OrphanedBlobs != 1 {
			t.Fatalf("expected 1 orphaned upload blob cleanup, got %+v", sweep1)
		}
		if _, err := lb.HeadObject(ctx, storage.ObjectKey(f.wsAID, sha256HexBytes([]byte("expired-data")))); !errors.Is(err, storage.ErrObjectNotFound) {
			t.Fatalf("expected expired pending upload blob removed, got %v", err)
		}

		// Confirm expired attachment is marked 'failed'.
		var expStatus string
		_ = db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT upload_status FROM attachments WHERE id = $1`, uuid.MustParse(expiredRes.Msg.AttachmentId)).Scan(&expStatus)
		})
		if expStatus != "failed" {
			t.Fatalf("expected expired pending attachment to become 'failed', got %q", expStatus)
		}

		// Advance clock past grace period (pending_delete_at was PostgreSQL now(), so use GracePeriod: 0
		// with Now set to time.Now().Add(time.Minute) so pending_delete_at <= cutoff regardless of wall clock).
		gcNow, err := storage.NewGarbageCollector(storage.GCConfig{
			Pool:        appPool,
			Backend:     lb,
			GracePeriod: 0,
			Now:         func() time.Time { return time.Now().UTC().Add(time.Minute) },
		})
		if err != nil {
			t.Fatalf("NewGarbageCollector immediate: %v", err)
		}
		sweep2, err := gcNow.SweepOnce(ctx)
		if err != nil {
			t.Fatalf("SweepOnce immediate: %v", err)
		}
		if sweep2.DeletedObjects != 1 {
			t.Fatalf("expected DeletedObjects=1, got %+v", sweep2)
		}
		checkObj(0, "deleted")

		if _, err := lb.HeadObject(ctx, storage.ObjectKey(f.wsAID, blobSHA)); !errors.Is(err, storage.ErrObjectNotFound) {
			t.Fatalf("expected physical blob to be deleted by GC, got %v", err)
		}

		// Re-uploading the deleted blob resurrects storage_objects to active with ref_count=1.
		advanceTime(1 * time.Minute)
		reupRes, err := svc.CreateUploadURL(bobWsACtx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
			WorkspaceId: f.wsAID.String(),
			Filename:    "reupload.txt",
			MimeType:    "text/plain",
			SizeBytes:   int64(len(blob)),
			Sha256:      blobSHA,
			Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		}))
		if err != nil {
			t.Fatalf("CreateUploadURL reupload: %v", err)
		}
		if reupRes.Msg.AlreadyVerified {
			t.Fatalf("expected AlreadyVerified=false after GC deleted blob")
		}
		putReq, _ := http.NewRequest(http.MethodPut, reupRes.Msg.UploadUrl, bytes.NewReader(blob))
		for k, v := range reupRes.Msg.UploadHeaders {
			if !strings.EqualFold(k, "Content-Length") {
				putReq.Header.Set(k, v)
			}
		}
		putResp, err := httpSrv.Client().Do(putReq)
		if err != nil {
			t.Fatalf("reupload HTTP PUT: %v", err)
		}
		_ = putResp.Body.Close()
		if putResp.StatusCode != http.StatusOK {
			t.Fatalf("reupload PUT status = %d", putResp.StatusCode)
		}
		if _, err := svc.ConfirmUpload(bobWsACtx, connect.NewRequest(&hubv1.ConfirmUploadRequest{
			WorkspaceId:  f.wsAID.String(),
			AttachmentId: reupRes.Msg.AttachmentId,
		})); err != nil {
			t.Fatalf("reupload ConfirmUpload: %v", err)
		}
		checkObj(1, "active")
	})
}

type flakyDeleteBackend struct {
	storage.Backend
}

func (f *flakyDeleteBackend) DeleteObject(context.Context, string) error {
	return errors.New("simulated storage outage")
}

func TestGarbageCollectorRunSurvivesSweepErrorsAndStops(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedIntegrationFixtures(t, sysPool)
	ctx := context.Background()

	lb, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       t.TempDir(),
		BaseURL:       "https://storage.example.invalid",
		SigningSecret: []byte("gc-run-test-signing-secret-32b"),
	})
	if err != nil {
		t.Fatalf("NewLocalBackend: %v", err)
	}

	// A pending_delete candidate guarantees every sweep hits the failing delete path.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO storage_objects (workspace_id, storage_backend, sha256, size_bytes, storage_uri, ref_count, gc_status, pending_delete_at)
			VALUES ($1, 'local', $2, 3, $3, 0, 'pending_delete', clock_timestamp() - interval '1 hour')`,
			f.wsAID, sha256HexBytes([]byte("gc-run")), storage.ObjectKey(f.wsAID, sha256HexBytes([]byte("gc-run"))))
		return err
	}); err != nil {
		t.Fatalf("seed pending_delete object: %v", err)
	}

	gc, err := storage.NewGarbageCollector(storage.GCConfig{
		Pool:        appPool,
		Backend:     &flakyDeleteBackend{Backend: lb},
		GracePeriod: time.Minute,
		Interval:    20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewGarbageCollector: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- gc.Run(runCtx) }()
	time.Sleep(80 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("GC Run returned %v, want context.Canceled after graceful stop", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("GC Run did not stop after context cancellation")
	}
}

func TestS3BackendHashObjectFallback(t *testing.T) {
	payload := []byte("checksum-less payload")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		// Deliberately omit x-amz-checksum-sha256 to exercise the fallback.
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	b, err := storage.NewS3Backend(storage.S3Config{
		Endpoint:        srv.URL,
		Region:          "us-east-1",
		Bucket:          "bucket",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret",
		ForcePathStyle:  true,
	})
	if err != nil {
		t.Fatalf("NewS3Backend: %v", err)
	}
	key := storage.ObjectKey(uuid.New(), sha256HexBytes(payload))
	meta, err := b.HashObject(context.Background(), key)
	if err != nil {
		t.Fatalf("HashObject: %v", err)
	}
	if meta.SizeBytes != int64(len(payload)) || meta.SHA256Hex != sha256HexBytes(payload) {
		t.Fatalf("unexpected hash meta: %+v", meta)
	}
}
