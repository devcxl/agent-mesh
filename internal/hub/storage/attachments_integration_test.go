package storage_test

import (
	"context"
	"net/http"
	"net/http/httptest"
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

func newLocalStorageHarness(t *testing.T, appPool *pgxpool.Pool, quotaBytes int64) (*storage.Service, *httptest.Server, string) {
	t.Helper()
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	root := t.TempDir()
	lb, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       root,
		BaseURL:       srv.URL,
		SigningSecret: []byte("attachments-integration-secret-32b"),
	})
	if err != nil {
		t.Fatalf("NewLocalBackend: %v", err)
	}
	handler = lb
	svc, err := storage.NewService(storage.ServiceConfig{
		Pool:                appPool,
		Backend:             lb,
		UploadTTL:           10 * time.Minute,
		DownloadTTL:         10 * time.Minute,
		WorkspaceQuotaBytes: quotaBytes,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc, srv, root
}

func createAndMaybeConfirm(
	t *testing.T,
	svc *storage.Service,
	srv *httptest.Server,
	ctx context.Context,
	wsID uuid.UUID,
	name string,
	blob []byte,
	confirm bool,
) *hubv1.CreateUploadURLResponse {
	t.Helper()
	created, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId: wsID.String(),
		Filename:    name,
		MimeType:    "application/octet-stream",
		SizeBytes:   int64(len(blob)),
		Sha256:      sha256HexBytes(blob),
		Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
	}))
	if err != nil {
		t.Fatalf("CreateUploadURL %s: %v", name, err)
	}
	if confirm {
		putUploadedBlob(t, srv, created.Msg, blob)
		if _, err := svc.ConfirmUpload(ctx, connect.NewRequest(&hubv1.ConfirmUploadRequest{
			WorkspaceId:  wsID.String(),
			AttachmentId: created.Msg.GetAttachmentId(),
		})); err != nil {
			t.Fatalf("ConfirmUpload %s: %v", name, err)
		}
	}
	return created.Msg
}

func insertAttachmentMessageBlock(t *testing.T, sysPool *pgxpool.Pool, wsID, attachmentID uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	providerID, modelID, agentID := uuid.New(), uuid.New(), uuid.New()
	sessionID, messageID, blockID := uuid.New(), uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO model_providers (id, name, provider_type, base_url) VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			providerID, "attach-ref-"+providerID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES ($1, $2, $3, 'Ref Model', 8192, 2048)`,
			modelID, providerID, "attach-ref-"+modelID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agents (id, workspace_id, name, model_id) VALUES ($1, $2, $3, $4)`,
			agentID, wsID, "attach-ref-"+agentID.String(), modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sessions (id, workspace_id, agent_id, title, status) VALUES ($1, $2, $3, 'ref session', 'active')`,
			sessionID, wsID, agentID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, workspace_id, session_id, role, status) VALUES ($1, $2, $3, 'user', 'completed')`,
			messageID, wsID, sessionID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO message_blocks (id, workspace_id, message_id, seq_index, block_type, attachment_id) VALUES ($1, $2, $3, 0, 'attachment', $4)`,
			blockID, wsID, messageID, attachmentID)
		return err
	}); err != nil {
		t.Fatalf("insert attachment message block: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, agentID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, providerID)
			return nil
		})
	})
}

func TestAttachmentListUsageAndDeleteIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedIntegrationFixtures(t, sysPool)
	t.Setenv(storage.WorkspaceQuotaEnv, "")
	svc, srv, root := newLocalStorageHarness(t, appPool, 1<<20)

	ctx := auth.WithScope(context.Background(), db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID})
	blobs := make([][]byte, 6)
	created := make([]*hubv1.CreateUploadURLResponse, 6)
	var wantBytes int64
	for i := range blobs {
		blobs[i] = []byte("attachment-list-" + uuid.NewString())
		wantBytes += int64(len(blobs[i]))
		created[i] = createAndMaybeConfirm(t, svc, srv, ctx, f.wsAID, "list-"+uuid.NewString()+".bin", blobs[i], i < 3)
	}

	// Page through with page_size=2 and verify stable composite pagination.
	seen := map[string]bool{}
	pages := 0
	token := ""
	for {
		resp, err := svc.ListAttachments(ctx, connect.NewRequest(&hubv1.ListAttachmentsRequest{
			WorkspaceId: f.wsAID.String(),
			PageSize:    2,
			PageToken:   token,
		}))
		if err != nil {
			t.Fatalf("ListAttachments page %d: %v", pages, err)
		}
		pages++
		if resp.Msg.GetTotalCount() != 6 {
			t.Fatalf("total_count = %d, want 6", resp.Msg.GetTotalCount())
		}
		if len(resp.Msg.GetAttachments()) > 2 {
			t.Fatalf("page returned %d attachments, want <= 2", len(resp.Msg.GetAttachments()))
		}
		for _, att := range resp.Msg.GetAttachments() {
			if seen[att.GetId()] {
				t.Fatalf("attachment %s returned on two pages", att.GetId())
			}
			seen[att.GetId()] = true
		}
		token = resp.Msg.GetNextPageToken()
		if token == "" {
			break
		}
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 6 || pages != 3 {
		t.Fatalf("paginated %d attachments in %d pages, want 6 in 3", len(seen), pages)
	}

	verifiedOnly, err := svc.ListAttachments(ctx, connect.NewRequest(&hubv1.ListAttachmentsRequest{
		WorkspaceId:  f.wsAID.String(),
		UploadStatus: hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED,
	}))
	if err != nil {
		t.Fatalf("ListAttachments verified filter: %v", err)
	}
	if verifiedOnly.Msg.GetTotalCount() != 3 || len(verifiedOnly.Msg.GetAttachments()) != 3 {
		t.Fatalf("verified filter total=%d len=%d, want 3/3", verifiedOnly.Msg.GetTotalCount(), len(verifiedOnly.Msg.GetAttachments()))
	}

	usage, err := svc.GetStorageUsage(ctx, connect.NewRequest(&hubv1.GetStorageUsageRequest{WorkspaceId: f.wsAID.String()}))
	if err != nil {
		t.Fatalf("GetStorageUsage: %v", err)
	}
	if usage.Msg.GetTotalBytes() != wantBytes || usage.Msg.GetVerifiedCount() != 3 || usage.Msg.GetPendingCount() != 3 {
		t.Fatalf("unexpected usage: %+v", usage.Msg)
	}
	if usage.Msg.GetQuotaBytes() != 1<<20 || usage.Msg.GetOverQuota() {
		t.Fatalf("unexpected quota flags: %+v", usage.Msg)
	}

	// Delete a verified attachment: tombstone in DB, object removed outside the tx.
	targetID := created[0].GetAttachmentId()
	objectPath := filepath.Join(root, storage.ObjectKey(f.wsAID, sha256HexBytes(blobs[0])))
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("expected uploaded object on disk: %v", err)
	}
	delKey := "delete-attach-" + uuid.NewString()
	first, err := svc.DeleteAttachment(ctx, connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId: f.wsAID.String(), AttachmentId: targetID, IdempotencyKey: delKey,
	}))
	if err != nil {
		t.Fatalf("DeleteAttachment: %v", err)
	}
	if !first.Msg.GetDeleted() || first.Msg.GetAlreadyDeleted() {
		t.Fatalf("unexpected first delete response: %+v", first.Msg)
	}
	if _, err := os.Stat(objectPath); !os.IsNotExist(err) {
		t.Fatalf("object still exists after delete: %v", err)
	}
	var deletedAt *time.Time
	var gcStatus string
	var refCount int
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT deleted_at FROM attachments WHERE id = $1`, targetID).Scan(&deletedAt); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT so.gc_status, so.ref_count
			FROM storage_objects so
			JOIN attachments a ON a.sha256 = so.sha256 AND a.workspace_id = so.workspace_id
			WHERE a.id = $1`, targetID).Scan(&gcStatus, &refCount)
	}); err != nil {
		t.Fatalf("inspect tombstone: %v", err)
	}
	if deletedAt == nil || gcStatus != "deleted" || refCount != 0 {
		t.Fatalf("tombstone state deleted_at=%v gc=%s refs=%d", deletedAt, gcStatus, refCount)
	}

	replay, err := svc.DeleteAttachment(ctx, connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId: f.wsAID.String(), AttachmentId: targetID, IdempotencyKey: delKey,
	}))
	if err != nil {
		t.Fatalf("DeleteAttachment idempotent replay: %v", err)
	}
	if !replay.Msg.GetDeleted() || replay.Msg.GetAttachmentId() != targetID {
		t.Fatalf("unexpected idempotent replay response: %+v", replay.Msg)
	}
	noKeyReplay, err := svc.DeleteAttachment(ctx, connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId: f.wsAID.String(), AttachmentId: targetID,
	}))
	if err != nil {
		t.Fatalf("DeleteAttachment no-key replay: %v", err)
	}
	if !noKeyReplay.Msg.GetAlreadyDeleted() {
		t.Fatalf("no-key replay = %+v, want already_deleted", noKeyReplay.Msg)
	}

	usage, err = svc.GetStorageUsage(ctx, connect.NewRequest(&hubv1.GetStorageUsageRequest{WorkspaceId: f.wsAID.String()}))
	if err != nil {
		t.Fatalf("GetStorageUsage after delete: %v", err)
	}
	if usage.Msg.GetTotalBytes() != wantBytes-int64(len(blobs[0])) || usage.Msg.GetVerifiedCount() != 2 {
		t.Fatalf("usage after delete: %+v", usage.Msg)
	}
	listAfter, err := svc.ListAttachments(ctx, connect.NewRequest(&hubv1.ListAttachmentsRequest{WorkspaceId: f.wsAID.String()}))
	if err != nil {
		t.Fatalf("ListAttachments after delete: %v", err)
	}
	if listAfter.Msg.GetTotalCount() != 5 {
		t.Fatalf("total after delete = %d, want 5", listAfter.Msg.GetTotalCount())
	}

	// A live message block must block deletion until it is removed.
	referencedID := created[1].GetAttachmentId()
	insertAttachmentMessageBlock(t, sysPool, f.wsAID, uuid.MustParse(referencedID))
	if _, err := svc.DeleteAttachment(ctx, connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId: f.wsAID.String(), AttachmentId: referencedID,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("delete referenced attachment error = %v, want FailedPrecondition", err)
	}
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM message_blocks WHERE attachment_id = $1`, referencedID)
		return err
	}); err != nil {
		t.Fatalf("remove message block: %v", err)
	}
	if _, err := svc.DeleteAttachment(ctx, connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId: f.wsAID.String(), AttachmentId: referencedID,
	})); err != nil {
		t.Fatalf("delete after block removal: %v", err)
	}
}

func TestAttachmentQuotaRacesReplayAndWorkspaceOverrideIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedIntegrationFixtures(t, sysPool)
	t.Setenv(storage.WorkspaceQuotaEnv, "")
	svc, srv, _ := newLocalStorageHarness(t, appPool, 100)

	ctx := auth.WithScope(context.Background(), db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID})
	firstBlob := []byte("quota-first-60-bytes-" + uuid.NewString())
	first, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId:    f.wsAID.String(),
		Filename:       "quota-first.bin",
		MimeType:       "application/octet-stream",
		SizeBytes:      int64(len(firstBlob)),
		Sha256:         sha256HexBytes(firstBlob),
		Kind:           hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		IdempotencyKey: "quota-first-key",
	}))
	if err != nil {
		t.Fatalf("first upload: %v", err)
	}
	replayed, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId:    f.wsAID.String(),
		Filename:       "quota-first.bin",
		MimeType:       "application/octet-stream",
		SizeBytes:      int64(len(firstBlob)),
		Sha256:         sha256HexBytes(firstBlob),
		Kind:           hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		IdempotencyKey: "quota-first-key",
	}))
	if err != nil {
		t.Fatalf("idempotent upload replay: %v", err)
	}
	if replayed.Msg.GetAttachmentId() != first.Msg.GetAttachmentId() {
		t.Fatalf("idempotent replay returned different attachment")
	}

	tooBig := []byte("quota-second-over-limit-" + uuid.NewString())
	if _, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId: f.wsAID.String(),
		Filename:    "quota-second.bin",
		MimeType:    "application/octet-stream",
		SizeBytes:   int64(len(tooBig)),
		Sha256:      sha256HexBytes(tooBig),
		Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
	})); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("over-quota upload error = %v, want ResourceExhausted", err)
	}

	putUploadedBlob(t, srv, first.Msg, firstBlob)
	if _, err := svc.ConfirmUpload(ctx, connect.NewRequest(&hubv1.ConfirmUploadRequest{
		WorkspaceId: f.wsAID.String(), AttachmentId: first.Msg.GetAttachmentId(),
	})); err != nil {
		t.Fatalf("confirm within quota: %v", err)
	}

	// Concurrent reservations must serialize: exactly one of N > quota uploads wins.
	aliceCtx := auth.WithScope(context.Background(), db.Scope{UserID: &f.aliceID, WorkspaceID: &f.wsBID})
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			blob := []byte("quota-race-" + uuid.NewString() + "-" + strings.Repeat("x", 40))
			_, err := svc.CreateUploadURL(aliceCtx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
				WorkspaceId: f.wsBID.String(),
				Filename:    "race-" + uuid.NewString() + ".bin",
				MimeType:    "application/octet-stream",
				SizeBytes:   int64(len(blob)),
				Sha256:      sha256HexBytes(blob),
				Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
			}))
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	successes, exhausted := 0, 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if connect.CodeOf(err) == connect.CodeResourceExhausted {
			exhausted++
			continue
		}
		t.Fatalf("unexpected concurrent quota error: %v", err)
	}
	if successes != 1 || exhausted != 7 {
		t.Fatalf("concurrent quota outcomes success=%d exhausted=%d, want 1/7", successes, exhausted)
	}

	// Per-workspace settings override the process default.
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET settings = '{"attachment_quota_bytes": 50}'::jsonb WHERE id = $1`, f.wsAID)
		return err
	}); err != nil {
		t.Fatalf("set workspace quota override: %v", err)
	}
	usage, err := svc.GetStorageUsage(ctx, connect.NewRequest(&hubv1.GetStorageUsageRequest{WorkspaceId: f.wsAID.String()}))
	if err != nil {
		t.Fatalf("GetStorageUsage with override: %v", err)
	}
	if usage.Msg.GetQuotaBytes() != 50 || !usage.Msg.GetOverQuota() {
		t.Fatalf("override usage = %+v, want quota=50 over_quota=true", usage.Msg)
	}
	// The already-reserved pending/verified bytes stay accounted, but a new
	// reservation is refused under the lowered override.
	small := []byte("x")
	if _, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId: f.wsAID.String(),
		Filename:    "quota-after-override.bin",
		MimeType:    "application/octet-stream",
		SizeBytes:   int64(len(small)),
		Sha256:      sha256HexBytes(small),
		Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
	})); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("upload after lowered override error = %v, want ResourceExhausted", err)
	}
}

func TestAttachmentListInvalidCursorIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedIntegrationFixtures(t, sysPool)
	svc, _, _ := newLocalStorageHarness(t, appPool, 0)
	ctx := auth.WithScope(context.Background(), db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID})
	if _, err := svc.ListAttachments(ctx, connect.NewRequest(&hubv1.ListAttachmentsRequest{
		WorkspaceId: f.wsAID.String(),
		PageToken:   "not-a-cursor",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid cursor error = %v, want InvalidArgument", err)
	}
}
