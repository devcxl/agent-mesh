package real_e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

const (
	pngFixtureSize     = 120
	pdfFixtureSize     = 200
	pendingFixtureSize = 100
	// Oversized is rejected only after the PNG tombstone releases quota:
	// 100 (pending) + 200 (PDF) + 400 = 700 > 500 bytes.
	oversizedFixtureSize = 400
)

func fixturePayload(prefix string, size int, fill byte) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = fill
	}
	copy(out, prefix)
	return out
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (f *e2eFixture) uploadAndConfirm(t *testing.T, sessionID, filename, mimeType string, data []byte, kind hubv1.AttachmentKind) *hubv1.Attachment {
	t.Helper()
	sha := sha256Hex(data)
	create, err := f.clients.storage.CreateUploadURL(context.Background(), connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		Filename:       filename,
		MimeType:       mimeType,
		SizeBytes:      int64(len(data)),
		Sha256:         sha,
		Kind:           kind,
		MetadataJson:   `{"fixture":"real-e2e"}`,
		IdempotencyKey: "real-e2e-upload-" + sha[:12],
	}))
	if err != nil {
		t.Fatalf("CreateUploadURL(%s): %v", filename, err)
	}
	if create.Msg.GetAlreadyVerified() {
		t.Fatalf("CreateUploadURL(%s) unexpectedly deduplicated an unseen object", filename)
	}
	uploadURL := create.Msg.GetUploadUrl()
	if !strings.HasPrefix(uploadURL, f.publicURL+"/objects") {
		t.Fatalf("upload URL %q does not target the real public listener %s/objects", uploadURL, f.publicURL)
	}

	headers := map[string]string{}
	for key, value := range create.Msg.GetUploadHeaders() {
		if strings.EqualFold(key, "content-length") {
			continue // net/http sets this from the bytes.Reader.
		}
		headers[key] = value
	}
	resp := doJSONRequest(t, http.MethodPut, uploadURL, bytes.NewReader(data), headers)
	body := readAll(t, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT %s returned %d: %s", uploadURL, resp.StatusCode, body)
	}

	confirm, err := f.clients.storage.ConfirmUpload(context.Background(), connect.NewRequest(&hubv1.ConfirmUploadRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		AttachmentId:   create.Msg.GetAttachmentId(),
		IdempotencyKey: "real-e2e-confirm-" + create.Msg.GetAttachmentId(),
	}))
	if err != nil {
		t.Fatalf("ConfirmUpload(%s): %v", filename, err)
	}
	att := confirm.Msg.GetAttachment()
	if att.GetId() != create.Msg.GetAttachmentId() {
		t.Fatalf("ConfirmUpload id = %s, want %s", att.GetId(), create.Msg.GetAttachmentId())
	}
	if att.GetUploadStatus() != hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED {
		t.Fatalf("attachment status = %s, want VERIFIED", att.GetUploadStatus())
	}
	if att.GetSizeBytes() != int64(len(data)) || !strings.EqualFold(att.GetSha256(), sha) {
		t.Fatalf("attachment metadata size/sha = %d/%s, want %d/%s",
			att.GetSizeBytes(), att.GetSha256(), len(data), sha)
	}
	if att.GetStorageBackend() != hubv1.StorageBackend_STORAGE_BACKEND_LOCAL {
		t.Fatalf("attachment backend = %s, want LOCAL", att.GetStorageBackend())
	}
	if att.GetVerifiedAt() == nil {
		t.Fatal("confirmed attachment has no verified_at")
	}
	if att.GetSessionId() != sessionID {
		t.Fatalf("attachment session = %q, want %q", att.GetSessionId(), sessionID)
	}
	return att
}

func testAttachments(t *testing.T, f *e2eFixture) {
	c := f.clients.storage
	_, sessionID := f.newSession(t, "Attachment fixture task", "local storage upload path")

	pngData := fixturePayload("\x89PNG\r\n\x1a\n", pngFixtureSize, 0x11)
	pdfData := fixturePayload("%PDF-1.7\n", pdfFixtureSize, 0x22)
	pngSHA := sha256Hex(pngData)

	// 1. Upload a PNG through the real local backend: CreateUploadURL returns a
	// presigned URL on the public listener; the HTTP PUT writes bytes; the
	// confirm path HEADs the object and verifies size + SHA-256.
	png := f.uploadAndConfirm(t, sessionID, "pixel.png", "image/png", pngData, hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD)

	// A pending upload reserves quota before confirmation.
	pending := fixturePayload("%PDF-1.7\npending", pendingFixtureSize, 0x33)
	pendingSHA := sha256Hex(pending)
	pendingURLResp, err := c.CreateUploadURL(context.Background(), connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		Filename:       "pending.pdf",
		MimeType:       "application/pdf",
		SizeBytes:      int64(len(pending)),
		Sha256:         pendingSHA,
		Kind:           hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		IdempotencyKey: "real-e2e-upload-pending-" + pendingSHA[:12],
	}))
	if err != nil {
		t.Fatalf("CreateUploadURL(pending): %v", err)
	}
	if pendingURLResp.Msg.GetUploadUrl() == "" {
		t.Fatal("pending upload did not return a presigned URL")
	}
	usage, err := c.GetStorageUsage(context.Background(), connect.NewRequest(&hubv1.GetStorageUsageRequest{WorkspaceId: f.boot.WorkspaceID}))
	if err != nil {
		t.Fatalf("GetStorageUsage after pending reservation: %v", err)
	}
	if usage.Msg.GetTotalBytes() != int64(pngFixtureSize+len(pending)) {
		t.Fatalf("pending usage total = %d, want %d", usage.Msg.GetTotalBytes(), pngFixtureSize+len(pending))
	}
	if usage.Msg.GetPendingCount() != 1 || usage.Msg.GetVerifiedCount() != 1 {
		t.Fatalf("pending/verified counts = %d/%d, want 1/1", usage.Msg.GetPendingCount(), usage.Msg.GetVerifiedCount())
	}
	if usage.Msg.GetQuotaBytes() != attachmentQuotaBytes {
		t.Fatalf("quota = %d, want %d", usage.Msg.GetQuotaBytes(), attachmentQuotaBytes)
	}
	// The pending row stays unconfirmed to prove reservations count against the
	// quota until deleted; it is not part of the verified list assertions.

	// 2. Upload the PDF too, then verify the exact bytes through the
	// presigned download URL.
	pdf := f.uploadAndConfirm(t, sessionID, "report.pdf", "application/pdf", pdfData, hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD)

	download, err := c.CreateDownloadURL(context.Background(), connect.NewRequest(&hubv1.CreateDownloadURLRequest{
		WorkspaceId:  f.boot.WorkspaceID,
		AttachmentId: png.GetId(),
	}))
	if err != nil {
		t.Fatalf("CreateDownloadURL(png): %v", err)
	}
	if !strings.HasPrefix(download.Msg.GetDownloadUrl(), f.publicURL+"/objects") {
		t.Fatalf("download URL %q does not target the real public listener", download.Msg.GetDownloadUrl())
	}
	resp := doJSONRequest(t, http.MethodGet, download.Msg.GetDownloadUrl(), nil, nil)
	got := readAll(t, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET download returned %d", resp.StatusCode)
	}
	if sha256Hex(got) != pngSHA || !bytes.Equal(got, pngData) {
		t.Fatalf("downloaded PNG bytes do not match upload (sha=%s want %s)", sha256Hex(got), pngSHA)
	}

	// 3. ConfirmUpload is idempotent for the same key and does not double count.
	replay, err := c.ConfirmUpload(context.Background(), connect.NewRequest(&hubv1.ConfirmUploadRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		AttachmentId:   png.GetId(),
		IdempotencyKey: "real-e2e-confirm-" + png.GetId(),
	}))
	if err != nil {
		t.Fatalf("ConfirmUpload replay: %v", err)
	}
	if replay.Msg.GetAttachment().GetId() != png.GetId() || replay.Msg.GetAttachment().GetUploadStatus() != hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED {
		t.Fatalf("ConfirmUpload replay returned %+v", replay.Msg.GetAttachment())
	}

	// 4. Filters and counts must agree with what went through the service.
	list, err := c.ListAttachments(context.Background(), connect.NewRequest(&hubv1.ListAttachmentsRequest{
		WorkspaceId:  f.boot.WorkspaceID,
		SessionId:    sessionID,
		Kind:         hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		UploadStatus: hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED,
		PageSize:     10,
	}))
	if err != nil {
		t.Fatalf("ListAttachments: %v", err)
	}
	if list.Msg.GetTotalCount() != 2 || len(list.Msg.GetAttachments()) != 2 {
		t.Fatalf("ListAttachments returned total=%d page=%d, want 2/2", list.Msg.GetTotalCount(), len(list.Msg.GetAttachments()))
	}
	seen := map[string]bool{}
	for _, att := range list.Msg.GetAttachments() {
		seen[att.GetId()] = true
	}
	if !seen[png.GetId()] || !seen[pdf.GetId()] {
		t.Fatalf("ListAttachments missing uploaded ids: %+v", seen)
	}

	// 5. Usage includes all three reservations: pending + verified PNG + PDF.
	usage, err = c.GetStorageUsage(context.Background(), connect.NewRequest(&hubv1.GetStorageUsageRequest{WorkspaceId: f.boot.WorkspaceID}))
	if err != nil {
		t.Fatalf("GetStorageUsage after uploads: %v", err)
	}
	if usage.Msg.GetTotalBytes() != int64(pngFixtureSize+pendingFixtureSize+pdfFixtureSize) {
		t.Fatalf("usage total = %d, want %d", usage.Msg.GetTotalBytes(), pngFixtureSize+pendingFixtureSize+pdfFixtureSize)
	}

	// 6. DeleteAttachment tombstones the row, releases quota, and is idempotent.
	deleted, err := c.DeleteAttachment(context.Background(), connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		AttachmentId:   png.GetId(),
		IdempotencyKey: "real-e2e-delete-" + png.GetId(),
	}))
	if err != nil {
		t.Fatalf("DeleteAttachment(png): %v", err)
	}
	if !deleted.Msg.GetDeleted() || deleted.Msg.GetAlreadyDeleted() {
		t.Fatalf("DeleteAttachment returned deleted=%v already=%v, want true/false",
			deleted.Msg.GetDeleted(), deleted.Msg.GetAlreadyDeleted())
	}
	deletedAgain, err := c.DeleteAttachment(context.Background(), connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		AttachmentId:   png.GetId(),
		IdempotencyKey: "real-e2e-delete-again-" + png.GetId(),
	}))
	if err != nil {
		t.Fatalf("DeleteAttachment replay: %v", err)
	}
	if !deletedAgain.Msg.GetDeleted() || !deletedAgain.Msg.GetAlreadyDeleted() {
		t.Fatalf("DeleteAttachment replay returned deleted=%v already=%v, want true/true",
			deletedAgain.Msg.GetDeleted(), deletedAgain.Msg.GetAlreadyDeleted())
	}

	// Tombstones disappear from the live list and cannot be downloaded.
	list, err = c.ListAttachments(context.Background(), connect.NewRequest(&hubv1.ListAttachmentsRequest{
		WorkspaceId: f.boot.WorkspaceID,
		SessionId:   sessionID,
		PageSize:    10,
	}))
	if err != nil {
		t.Fatalf("ListAttachments after delete: %v", err)
	}
	if list.Msg.GetTotalCount() != 2 {
		t.Fatalf("ListAttachments after delete total = %d, want 2 (pending+pdf)", list.Msg.GetTotalCount())
	}
	for _, att := range list.Msg.GetAttachments() {
		if att.GetId() == png.GetId() {
			t.Fatal("tombstoned PNG is still listed")
		}
	}
	if _, err := c.CreateDownloadURL(context.Background(), connect.NewRequest(&hubv1.CreateDownloadURLRequest{
		WorkspaceId:  f.boot.WorkspaceID,
		AttachmentId: png.GetId(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("CreateDownloadURL(deleted png) code = %s, want NotFound (err=%v)", connect.CodeOf(err), err)
	}

	// 7. Quota is enforced after the tombstone released 120 bytes. Existing
	// reservations are 100 (pending) + 200 (pdf) = 300, so a 400-byte object
	// is rejected instead of silently overshooting the 500-byte quota.
	tooBig := fixturePayload("oversized", oversizedFixtureSize, 0x44)
	_, err = c.CreateUploadURL(context.Background(), connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		Filename:       "too-big.bin",
		MimeType:       "application/octet-stream",
		SizeBytes:      int64(len(tooBig)),
		Sha256:         sha256Hex(tooBig),
		Kind:           hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		IdempotencyKey: "real-e2e-upload-too-big",
	}))
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("CreateUploadURL over quota code = %s, want ResourceExhausted (err=%v)", connect.CodeOf(err), err)
	}

	// 8. Delete the PDF too so the usage assertion also covers verifying-count
	// decrement on a second tombstone.
	if _, err := c.DeleteAttachment(context.Background(), connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		AttachmentId:   pdf.GetId(),
		IdempotencyKey: "real-e2e-delete-" + pdf.GetId(),
	})); err != nil {
		t.Fatalf("DeleteAttachment(pdf): %v", err)
	}
	usage, err = c.GetStorageUsage(context.Background(), connect.NewRequest(&hubv1.GetStorageUsageRequest{WorkspaceId: f.boot.WorkspaceID}))
	if err != nil {
		t.Fatalf("GetStorageUsage after deletes: %v", err)
	}
	if usage.Msg.GetTotalBytes() != int64(pendingFixtureSize) || usage.Msg.GetVerifiedCount() != 0 || usage.Msg.GetPendingCount() != 1 {
		t.Fatalf("usage after deletes total=%d verified=%d pending=%d, want %d/0/1",
			usage.Msg.GetTotalBytes(), usage.Msg.GetVerifiedCount(), usage.Msg.GetPendingCount(), pendingFixtureSize)
	}
	if usage.Msg.GetOverQuota() {
		t.Fatal("usage reports over_quota after tombstones released space")
	}
}
