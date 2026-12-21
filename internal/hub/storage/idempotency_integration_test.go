package storage_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/storage"
)

type countingBackend struct {
	storage.Backend
	headCalls atomic.Int32
}

func (b *countingBackend) HeadObject(ctx context.Context, key string) (storage.ObjectMeta, error) {
	b.headCalls.Add(1)
	return b.Backend.HeadObject(ctx, key)
}

func countIdempotencyRows(t *testing.T, sysPool *pgxpool.Pool, wsID uuid.UUID, key string) int {
	t.Helper()
	var n int
	if err := sysPool.QueryRow(context.Background(),
		`SELECT count(*) FROM hub_idempotency_keys WHERE workspace_id = $1 AND idempotency_key = $2`,
		wsID, key).Scan(&n); err != nil {
		t.Fatalf("count idempotency key %q: %v", key, err)
	}
	return n
}

func countAttachmentRows(t *testing.T, sysPool *pgxpool.Pool, wsID uuid.UUID, sha string) int {
	t.Helper()
	var n int
	if err := sysPool.QueryRow(context.Background(),
		`SELECT count(*) FROM attachments WHERE workspace_id = $1 AND sha256 = $2`,
		wsID, sha).Scan(&n); err != nil {
		t.Fatalf("count attachments for sha %s: %v", sha, err)
	}
	return n
}

func putUploadedBlob(t *testing.T, srv *httptest.Server, res *hubv1.CreateUploadURLResponse, blob []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, res.GetUploadUrl(), bytes.NewReader(blob))
	if err != nil {
		t.Fatalf("build upload request: %v", err)
	}
	for k, v := range res.GetUploadHeaders() {
		if !strings.EqualFold(k, "Content-Length") {
			req.Header.Set(k, v)
		}
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("upload blob: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload blob status = %d", resp.StatusCode)
	}
}

// TestStorageIdempotencyConcurrencyIntegration pins the shared idempotency
// contract for storage RPCs against real PostgreSQL + RLS: concurrent same-key
// CreateUploadURL/ConfirmUpload execute once, replays return the recorded
// response, fingerprint conflicts are rejected, and failures release the claim.
func TestStorageIdempotencyConcurrencyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedIntegrationFixtures(t, sysPool)

	var handler http.Handler
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	lb, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       t.TempDir(),
		BaseURL:       httpSrv.URL,
		SigningSecret: []byte("idempotency-test-secret-key-32bytes"),
	})
	if err != nil {
		t.Fatalf("NewLocalBackend: %v", err)
	}
	handler = lb
	backend := &countingBackend{Backend: lb}

	svc, err := storage.NewService(storage.ServiceConfig{
		Pool:           appPool,
		Backend:        backend,
		UploadTTL:      10 * time.Minute,
		DownloadTTL:    10 * time.Minute,
		IdempotencyTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	ctx := auth.WithScope(context.Background(), db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID})

	// --- Concurrent same-key CreateUploadURL executes once and both replay. ---
	blob := []byte("storage-idempotency-concurrent-upload")
	blobSHA := sha256HexBytes(blob)
	createReq := &hubv1.CreateUploadURLRequest{
		WorkspaceId:    f.wsAID.String(),
		Filename:       "concurrent.txt",
		MimeType:       "text/plain",
		SizeBytes:      int64(len(blob)),
		Sha256:         blobSHA,
		Kind:           hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		IdempotencyKey: "storage-idem-create-concurrent",
	}
	type createOutcome struct {
		resp *connect.Response[hubv1.CreateUploadURLResponse]
		err  error
	}
	createResults := make(chan createOutcome, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := svc.CreateUploadURL(ctx, connect.NewRequest(createReq))
			createResults <- createOutcome{resp: resp, err: err}
		}()
	}
	wg.Wait()
	close(createResults)

	var attachmentID, uploadURL string
	for out := range createResults {
		if out.err != nil {
			t.Fatalf("concurrent same-key CreateUploadURL: %v", out.err)
		}
		if attachmentID == "" {
			attachmentID = out.resp.Msg.GetAttachmentId()
			uploadURL = out.resp.Msg.GetUploadUrl()
			continue
		}
		if out.resp.Msg.GetAttachmentId() != attachmentID || out.resp.Msg.GetUploadUrl() != uploadURL {
			t.Fatalf("concurrent CreateUploadURL diverged: %s/%s vs %s/%s",
				out.resp.Msg.GetAttachmentId(), out.resp.Msg.GetUploadUrl(), attachmentID, uploadURL)
		}
	}
	if attachmentID == "" || uploadURL == "" {
		t.Fatal("concurrent CreateUploadURL returned an empty attachment/url")
	}
	if got := countAttachmentRows(t, sysPool, f.wsAID, blobSHA); got != 1 {
		t.Fatalf("concurrent CreateUploadURL persisted %d attachment rows, want 1", got)
	}

	replayCreate, err := svc.CreateUploadURL(ctx, connect.NewRequest(createReq))
	if err != nil {
		t.Fatalf("CreateUploadURL replay: %v", err)
	}
	if replayCreate.Msg.GetAttachmentId() != attachmentID || replayCreate.Msg.GetUploadUrl() != uploadURL {
		t.Fatalf("CreateUploadURL replay diverged: %s/%s", replayCreate.Msg.GetAttachmentId(), replayCreate.Msg.GetUploadUrl())
	}

	// --- Same key, different fingerprint is a conflict. ---
	conflictReq := &hubv1.CreateUploadURLRequest{
		WorkspaceId:    f.wsAID.String(),
		Filename:       "concurrent-other.txt",
		MimeType:       "text/plain",
		SizeBytes:      int64(len(blob)),
		Sha256:         blobSHA,
		Kind:           hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		IdempotencyKey: "storage-idem-create-concurrent",
	}
	if _, err := svc.CreateUploadURL(ctx, connect.NewRequest(conflictReq)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("reused upload key with different payload error = %v, want AlreadyExists", err)
	}

	// --- Concurrent same-key ConfirmUpload executes once. ---
	putUploadedBlob(t, httpSrv, replayCreate.Msg, blob)
	confirmReq := &hubv1.ConfirmUploadRequest{
		WorkspaceId:    f.wsAID.String(),
		AttachmentId:   attachmentID,
		IdempotencyKey: "storage-idem-confirm-concurrent",
	}
	headsBefore := backend.headCalls.Load()
	type confirmOutcome struct {
		resp *connect.Response[hubv1.ConfirmUploadResponse]
		err  error
	}
	confirmResults := make(chan confirmOutcome, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := svc.ConfirmUpload(ctx, connect.NewRequest(confirmReq))
			confirmResults <- confirmOutcome{resp: resp, err: err}
		}()
	}
	wg.Wait()
	close(confirmResults)

	for out := range confirmResults {
		if out.err != nil {
			t.Fatalf("concurrent same-key ConfirmUpload: %v", out.err)
		}
		if got := out.resp.Msg.GetAttachment().GetId(); got != attachmentID {
			t.Fatalf("confirmed attachment = %s, want %s", got, attachmentID)
		}
		if got := out.resp.Msg.GetAttachment().GetUploadStatus(); got != hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED {
			t.Fatalf("confirmed upload status = %v, want VERIFIED", got)
		}
	}
	if got := backend.headCalls.Load() - headsBefore; got != 1 {
		t.Fatalf("concurrent ConfirmUpload called HeadObject %d times, want 1", got)
	}
	if got := countAttachmentRows(t, sysPool, f.wsAID, blobSHA); got != 1 {
		t.Fatalf("concurrent ConfirmUpload persisted %d attachment rows, want 1", got)
	}
	var storageObjects int
	if err := sysPool.QueryRow(context.Background(),
		`SELECT count(*) FROM storage_objects WHERE workspace_id = $1 AND sha256 = $2`,
		f.wsAID, blobSHA).Scan(&storageObjects); err != nil {
		t.Fatalf("count storage_objects: %v", err)
	}
	if storageObjects != 1 {
		t.Fatalf("concurrent ConfirmUpload persisted %d storage_objects, want 1", storageObjects)
	}

	// --- Failure releases the claim so the same key can be retried. ---
	retryBlob := []byte("storage-idempotency-retry")
	retrySHA := sha256HexBytes(retryBlob)
	retryCreate, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId: f.wsAID.String(),
		Filename:    "retry.txt",
		MimeType:    "text/plain",
		SizeBytes:   int64(len(retryBlob)),
		Sha256:      retrySHA,
		Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
	}))
	if err != nil {
		t.Fatalf("CreateUploadURL before retry: %v", err)
	}
	retryConfirm := &hubv1.ConfirmUploadRequest{
		WorkspaceId:    f.wsAID.String(),
		AttachmentId:   retryCreate.Msg.GetAttachmentId(),
		IdempotencyKey: "storage-idem-confirm-retry",
	}
	if _, err := svc.ConfirmUpload(ctx, connect.NewRequest(retryConfirm)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("ConfirmUpload before PUT error = %v, want FailedPrecondition", err)
	}
	if got := countIdempotencyRows(t, sysPool, f.wsAID, retryConfirm.GetIdempotencyKey()); got != 0 {
		t.Fatalf("failed ConfirmUpload left %d idempotency claims, want 0", got)
	}
	putUploadedBlob(t, httpSrv, retryCreate.Msg, retryBlob)
	retried, err := svc.ConfirmUpload(ctx, connect.NewRequest(retryConfirm))
	if err != nil {
		t.Fatalf("ConfirmUpload retry after failed claim: %v", err)
	}
	if got := retried.Msg.GetAttachment().GetUploadStatus(); got != hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED {
		t.Fatalf("retry upload status = %v, want VERIFIED", got)
	}
	if got := countIdempotencyRows(t, sysPool, f.wsAID, retryConfirm.GetIdempotencyKey()); got != 1 {
		t.Fatalf("successful retry idempotency rows = %d, want 1", got)
	}
}
