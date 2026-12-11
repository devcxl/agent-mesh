package hubclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

// Attachment kinds accepted by CreateUploadURL, in the short lowercase spelling
// the application maps onto hub.v1.AttachmentKind.
const (
	AttachmentKindUserUpload      = "user_upload"
	AttachmentKindAgentArtifact   = "agent_artifact"
	AttachmentKindToolOutput      = "tool_output"
	AttachmentKindCheckpointDiff  = "checkpoint_diff"
	AttachmentKindGitPatch        = "git_patch"
	AttachmentKindGitBundle       = "git_bundle"
	AttachmentKindUnspecified     = "unspecified"
	attachmentKindProtoPrefix     = "ATTACHMENT_KIND_"
	uploadStatusProtoPrefix       = "UPLOAD_STATUS_"
	storageBackendProtoPrefix     = "STORAGE_BACKEND_"
	DefaultAttachmentPageSize     = 100
	MaxAttachmentDownloadBytes    = 128 << 20
	attachmentListPageSizeMaximum = 200
)

// ErrObjectTooLarge reports that a presigned download exceeded the byte cap the
// caller set. It protects the desktop from unbounded foreign-host responses.
var ErrObjectTooLarge = errors.New("hubclient: object exceeds download limit")

// ErrInvalidAttachment reports a malformed upload/list request the Hub would
// reject. Validating locally keeps a bad file from reserving quota.
var ErrInvalidAttachment = errors.New("hubclient: invalid attachment request")

// Attachment is the StorageService's attachment metadata without leaking
// protobuf types into the application layer.
type Attachment struct {
	ID             string
	WorkspaceID    string
	SessionID      string
	Kind           string
	Filename       string
	MimeType       string
	SizeBytes      int64
	SHA256         string
	StorageBackend string
	UploadStatus   string
	MetadataJSON   string
	VerifiedAt     time.Time
	ExpiresAt      time.Time
	CreatedAt      time.Time
}

// IsImage reports whether the attachment's MIME type is one the desktop can
// preview inline (PNG, JPEG or GIF).
func (a Attachment) IsImage() bool {
	switch strings.ToLower(strings.TrimSpace(a.MimeType)) {
	case "image/png", "image/jpeg", "image/jpg", "image/gif":
		return true
	default:
		return false
	}
}

// StorageUsage is the workspace quota snapshot from GetStorageUsage.
type StorageUsage struct {
	TotalBytes    int64
	VerifiedCount int64
	PendingCount  int64
	QuotaBytes    int64
	OverQuota     bool
}

// HasQuota reports whether the workspace has a finite quota.
func (u StorageUsage) HasQuota() bool { return u.QuotaBytes > 0 }

// AttachmentPage is one page of ListAttachments plus the live total.
type AttachmentPage struct {
	Attachments   []Attachment
	Total         int64
	NextPageToken string
}

// UploadTicket is the presigned upload the client PUTs the file bytes to.
type UploadTicket struct {
	AttachmentID    string
	URL             string
	Headers         map[string]string
	ExpiresAt       time.Time
	AlreadyVerified bool
}

// DownloadTicket is the presigned download plus the attachment metadata.
type DownloadTicket struct {
	URL        string
	ExpiresAt  time.Time
	Attachment Attachment
}

// DeleteAttachmentResult reports the tombstone end state.
type DeleteAttachmentResult struct {
	AttachmentID   string
	Deleted        bool
	AlreadyDeleted bool
}

// CreateUploadInput is the metadata of one user upload.
type CreateUploadInput struct {
	WorkspaceID    string
	SessionID      string
	Filename       string
	MimeType       string
	SizeBytes      int64
	SHA256         string
	Kind           string
	MetadataJSON   string
	IdempotencyKey string
}

// ListAttachmentsInput filters the attachment list. Empty session/task/kind/
// status mean "no filter"; PageSize <= 0 selects the server default.
type ListAttachmentsInput struct {
	WorkspaceID  string
	SessionID    string
	TaskID       string
	Kind         string
	UploadStatus string
	PageSize     int32
	PageToken    string
}

// CreateUploadURL reserves quota and returns a presigned upload URL. The caller
// PUTs the bytes to ticket.URL with ticket.Headers, then calls ConfirmUpload.
func (c *Client) CreateUploadURL(ctx context.Context, in CreateUploadInput) (UploadTicket, error) {
	if strings.TrimSpace(in.WorkspaceID) == "" {
		return UploadTicket{}, fmt.Errorf("%w: workspace id is required", ErrInvalidAttachment)
	}
	filename := strings.TrimSpace(in.Filename)
	if filename == "" {
		return UploadTicket{}, fmt.Errorf("%w: filename is required", ErrInvalidAttachment)
	}
	if in.SizeBytes < 0 {
		return UploadTicket{}, fmt.Errorf("%w: size must be non-negative", ErrInvalidAttachment)
	}
	sha := normalizeSHA256(in.SHA256)
	if !validSHA256(sha) {
		return UploadTicket{}, fmt.Errorf("%w: sha256 must be 64 hex characters", ErrInvalidAttachment)
	}
	kind, known := AttachmentKindValue(in.Kind)
	if !known {
		return UploadTicket{}, fmt.Errorf("%w: unknown attachment kind %q", ErrInvalidAttachment, in.Kind)
	}
	req := &hubv1.CreateUploadURLRequest{
		WorkspaceId:    in.WorkspaceID,
		SessionId:      strings.TrimSpace(in.SessionID),
		Filename:       filename,
		MimeType:       strings.TrimSpace(in.MimeType),
		SizeBytes:      in.SizeBytes,
		Sha256:         sha,
		Kind:           kind,
		MetadataJson:   strings.TrimSpace(in.MetadataJSON),
		IdempotencyKey: in.IdempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.CreateUploadURLResponse], error) {
		return c.storage.CreateUploadURL(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return UploadTicket{}, wrapAuthError(err)
	}
	ticket := UploadTicket{
		AttachmentID:    resp.GetAttachmentId(),
		URL:             resp.GetUploadUrl(),
		Headers:         cloneStringMap(resp.GetUploadHeaders()),
		AlreadyVerified: resp.GetAlreadyVerified(),
	}
	if resp.GetExpiresAt() != nil {
		ticket.ExpiresAt = resp.GetExpiresAt().AsTime()
	}
	if ticket.AttachmentID == "" {
		return UploadTicket{}, errors.New("hubclient: upload ticket has no attachment id")
	}
	if !ticket.AlreadyVerified && ticket.URL == "" {
		return UploadTicket{}, errors.New("hubclient: upload ticket has no URL")
	}
	return ticket, nil
}

// ConfirmUpload verifies the uploaded object and marks the attachment verified.
func (c *Client) ConfirmUpload(ctx context.Context, workspaceID, attachmentID, idempotencyKey string) (Attachment, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(attachmentID) == "" {
		return Attachment{}, fmt.Errorf("%w: workspace and attachment ids are required", ErrInvalidAttachment)
	}
	req := &hubv1.ConfirmUploadRequest{
		WorkspaceId:    workspaceID,
		AttachmentId:   attachmentID,
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ConfirmUploadResponse], error) {
		return c.storage.ConfirmUpload(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return Attachment{}, wrapAuthError(err)
	}
	return attachmentFromProto(resp.GetAttachment()), nil
}

// CreateDownloadURL returns a presigned download URL for a live attachment.
func (c *Client) CreateDownloadURL(ctx context.Context, workspaceID, attachmentID string) (DownloadTicket, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(attachmentID) == "" {
		return DownloadTicket{}, fmt.Errorf("%w: workspace and attachment ids are required", ErrInvalidAttachment)
	}
	req := &hubv1.CreateDownloadURLRequest{WorkspaceId: workspaceID, AttachmentId: attachmentID}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.CreateDownloadURLResponse], error) {
		return c.storage.CreateDownloadURL(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return DownloadTicket{}, wrapAuthError(err)
	}
	ticket := DownloadTicket{
		URL:        resp.GetDownloadUrl(),
		Attachment: attachmentFromProto(resp.GetAttachment()),
	}
	if resp.GetExpiresAt() != nil {
		ticket.ExpiresAt = resp.GetExpiresAt().AsTime()
	}
	if ticket.URL == "" {
		return DownloadTicket{}, errors.New("hubclient: download ticket has no URL")
	}
	return ticket, nil
}

// ListAttachments returns one page of live attachments, newest first.
func (c *Client) ListAttachments(ctx context.Context, in ListAttachmentsInput) (AttachmentPage, error) {
	if strings.TrimSpace(in.WorkspaceID) == "" {
		return AttachmentPage{}, fmt.Errorf("%w: workspace id is required", ErrInvalidAttachment)
	}
	if in.PageSize < 0 {
		return AttachmentPage{}, fmt.Errorf("%w: page size must be non-negative", ErrInvalidAttachment)
	}
	pageSize := in.PageSize
	if pageSize == 0 {
		pageSize = DefaultAttachmentPageSize
	}
	if pageSize > attachmentListPageSizeMaximum {
		pageSize = attachmentListPageSizeMaximum
	}
	kind := hubv1.AttachmentKind_ATTACHMENT_KIND_UNSPECIFIED
	if strings.TrimSpace(in.Kind) != "" {
		value, ok := AttachmentKindValue(in.Kind)
		if !ok {
			return AttachmentPage{}, fmt.Errorf("%w: unknown attachment kind %q", ErrInvalidAttachment, in.Kind)
		}
		kind = value
	}
	status := hubv1.UploadStatus_UPLOAD_STATUS_UNSPECIFIED
	if strings.TrimSpace(in.UploadStatus) != "" {
		value, ok := UploadStatusValue(in.UploadStatus)
		if !ok {
			return AttachmentPage{}, fmt.Errorf("%w: unknown upload status %q", ErrInvalidAttachment, in.UploadStatus)
		}
		status = value
	}
	req := &hubv1.ListAttachmentsRequest{
		WorkspaceId:  in.WorkspaceID,
		SessionId:    strings.TrimSpace(in.SessionID),
		TaskId:       strings.TrimSpace(in.TaskID),
		Kind:         kind,
		UploadStatus: status,
		PageSize:     pageSize,
		PageToken:    in.PageToken,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListAttachmentsResponse], error) {
		return c.storage.ListAttachments(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return AttachmentPage{}, wrapAuthError(err)
	}
	page := AttachmentPage{
		Total:         resp.GetTotalCount(),
		NextPageToken: resp.GetNextPageToken(),
	}
	for _, item := range resp.GetAttachments() {
		page.Attachments = append(page.Attachments, attachmentFromProto(item))
	}
	return page, nil
}

// DeleteAttachment tombstones an attachment and releases its quota reservation.
func (c *Client) DeleteAttachment(ctx context.Context, workspaceID, attachmentID, idempotencyKey string) (DeleteAttachmentResult, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(attachmentID) == "" {
		return DeleteAttachmentResult{}, fmt.Errorf("%w: workspace and attachment ids are required", ErrInvalidAttachment)
	}
	req := &hubv1.DeleteAttachmentRequest{
		WorkspaceId:    workspaceID,
		AttachmentId:   attachmentID,
		IdempotencyKey: idempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.DeleteAttachmentResponse], error) {
		return c.storage.DeleteAttachment(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return DeleteAttachmentResult{}, wrapAuthError(err)
	}
	out := DeleteAttachmentResult{
		AttachmentID:   resp.GetAttachmentId(),
		Deleted:        resp.GetDeleted(),
		AlreadyDeleted: resp.GetAlreadyDeleted(),
	}
	if out.AttachmentID == "" {
		out.AttachmentID = attachmentID
	}
	return out, nil
}

// GetStorageUsage returns the workspace's live byte usage and quota.
func (c *Client) GetStorageUsage(ctx context.Context, workspaceID string) (StorageUsage, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return StorageUsage{}, fmt.Errorf("%w: workspace id is required", ErrInvalidAttachment)
	}
	req := &hubv1.GetStorageUsageRequest{WorkspaceId: workspaceID}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.GetStorageUsageResponse], error) {
		return c.storage.GetStorageUsage(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return StorageUsage{}, wrapAuthError(err)
	}
	return StorageUsage{
		TotalBytes:    resp.GetTotalBytes(),
		VerifiedCount: resp.GetVerifiedCount(),
		PendingCount:  resp.GetPendingCount(),
		QuotaBytes:    resp.GetQuotaBytes(),
		OverQuota:     resp.GetOverQuota(),
	}, nil
}

// PutObject uploads bytes to a presigned URL. It uses a client that never
// attaches Hub credentials, so a foreign storage host cannot observe the
// bearer token. Headers returned by CreateUploadURL are applied verbatim except
// for ones net/http or security own.
func (c *Client) PutObject(ctx context.Context, rawURL string, headers map[string]string, data []byte) error {
	if err := validateObjectURL(rawURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("hubclient: build upload request: %w", err)
	}
	req.ContentLength = int64(len(data))
	for key, value := range headers {
		if skipObjectHeader(key) {
			continue
		}
		req.Header.Set(key, value)
	}
	resp, err := c.objects.Do(req)
	if err != nil {
		return fmt.Errorf("hubclient: upload object: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("hubclient: object upload failed: %s", resp.Status)
	}
	return nil
}

// GetObject downloads a presigned object without Hub credentials and caps the
// response at limit bytes. limit <= 0 uses MaxAttachmentDownloadBytes.
func (c *Client) GetObject(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	if err := validateObjectURL(rawURL); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = MaxAttachmentDownloadBytes
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("hubclient: build download request: %w", err)
	}
	resp, err := c.objects.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hubclient: download object: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("hubclient: object download failed: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("hubclient: read object: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, ErrObjectTooLarge
	}
	return body, nil
}

// StorageService exposes the generated storage client for fixtures and tests.
func (c *Client) StorageService() hubv1connect.StorageServiceClient { return c.storage }

// AttachmentKindValue maps a short/proto kind spelling to the proto enum. An
// empty string selects user_upload.
func AttachmentKindValue(kind string) (hubv1.AttachmentKind, bool) {
	k := strings.ToLower(strings.TrimSpace(kind))
	k = strings.ToLower(strings.TrimPrefix(strings.ToUpper(k), attachmentKindProtoPrefix))
	switch k {
	case "", AttachmentKindUserUpload:
		return hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD, true
	case AttachmentKindAgentArtifact:
		return hubv1.AttachmentKind_ATTACHMENT_KIND_AGENT_ARTIFACT, true
	case AttachmentKindToolOutput:
		return hubv1.AttachmentKind_ATTACHMENT_KIND_TOOL_OUTPUT, true
	case AttachmentKindCheckpointDiff:
		return hubv1.AttachmentKind_ATTACHMENT_KIND_CHECKPOINT_DIFF, true
	case AttachmentKindGitPatch:
		return hubv1.AttachmentKind_ATTACHMENT_KIND_GIT_PATCH, true
	case AttachmentKindGitBundle:
		return hubv1.AttachmentKind_ATTACHMENT_KIND_GIT_BUNDLE, true
	default:
		return hubv1.AttachmentKind_ATTACHMENT_KIND_UNSPECIFIED, false
	}
}

// UploadStatusValue maps a short/proto upload status to the proto enum.
func UploadStatusValue(status string) (hubv1.UploadStatus, bool) {
	s := strings.ToUpper(strings.TrimSpace(status))
	s = strings.TrimPrefix(s, uploadStatusProtoPrefix)
	switch s {
	case "":
		return hubv1.UploadStatus_UPLOAD_STATUS_UNSPECIFIED, true
	case "PENDING":
		return hubv1.UploadStatus_UPLOAD_STATUS_PENDING, true
	case "UPLOADED":
		return hubv1.UploadStatus_UPLOAD_STATUS_UPLOADED, true
	case "VERIFIED":
		return hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED, true
	case "FAILED":
		return hubv1.UploadStatus_UPLOAD_STATUS_FAILED, true
	default:
		return hubv1.UploadStatus_UPLOAD_STATUS_UNSPECIFIED, false
	}
}

func attachmentFromProto(pb *hubv1.Attachment) Attachment {
	if pb == nil {
		return Attachment{}
	}
	out := Attachment{
		ID:             pb.GetId(),
		WorkspaceID:    pb.GetWorkspaceId(),
		SessionID:      pb.GetSessionId(),
		Kind:           normalizeProtoEnum(pb.GetKind().String(), attachmentKindProtoPrefix),
		Filename:       pb.GetFilename(),
		MimeType:       pb.GetMimeType(),
		SizeBytes:      pb.GetSizeBytes(),
		SHA256:         normalizeSHA256(pb.GetSha256()),
		StorageBackend: normalizeProtoEnum(pb.GetStorageBackend().String(), storageBackendProtoPrefix),
		UploadStatus:   normalizeProtoEnum(pb.GetUploadStatus().String(), uploadStatusProtoPrefix),
		MetadataJSON:   pb.GetMetadataJson(),
	}
	if pb.GetVerifiedAt() != nil {
		out.VerifiedAt = pb.GetVerifiedAt().AsTime()
	}
	if pb.GetExpiresAt() != nil {
		out.ExpiresAt = pb.GetExpiresAt().AsTime()
	}
	if pb.GetCreatedAt() != nil {
		out.CreatedAt = pb.GetCreatedAt().AsTime()
	}
	return out
}

func normalizeProtoEnum(value, prefix string) string {
	value = strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(value)), prefix)
	return strings.ToLower(value)
}

func normalizeSHA256(sha string) string {
	return strings.ToLower(strings.TrimSpace(sha))
}

func validSHA256(sha string) bool {
	if len(sha) != 64 {
		return false
	}
	for _, r := range sha {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func validateObjectURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: invalid object URL", ErrInvalidAttachment)
	}
	return nil
}

// skipObjectHeader drops headers the presigned request must not forward:
// credentials, cookies, Host and Content-Length (net/http owns the latter).
func skipObjectHeader(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "authorization", "cookie", "host", "content-length":
		return true
	default:
		return false
	}
}
