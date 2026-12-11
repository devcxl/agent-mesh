package hubclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

type storageStub struct {
	mu sync.Mutex

	createResp *hubv1.CreateUploadURLResponse
	createReq  *hubv1.CreateUploadURLRequest
	createErr  error

	confirmResp *hubv1.ConfirmUploadResponse
	confirmReq  *hubv1.ConfirmUploadRequest
	confirmErr  error

	downloadResp *hubv1.CreateDownloadURLResponse
	downloadErr  error

	listResp *hubv1.ListAttachmentsResponse
	listReq  *hubv1.ListAttachmentsRequest
	listErr  error

	deleteResp *hubv1.DeleteAttachmentResponse
	deleteReq  *hubv1.DeleteAttachmentRequest
	deleteErr  error

	usageResp *hubv1.GetStorageUsageResponse
	usageErr  error
}

func (s *storageStub) CreateUploadURL(_ context.Context, req *connect.Request[hubv1.CreateUploadURLRequest]) (*connect.Response[hubv1.CreateUploadURLResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.createReq = req.Msg
	if s.createErr != nil {
		return nil, s.createErr
	}
	return connect.NewResponse(s.createResp), nil
}

func (s *storageStub) ConfirmUpload(_ context.Context, req *connect.Request[hubv1.ConfirmUploadRequest]) (*connect.Response[hubv1.ConfirmUploadResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.confirmReq = req.Msg
	if s.confirmErr != nil {
		return nil, s.confirmErr
	}
	return connect.NewResponse(s.confirmResp), nil
}

func (s *storageStub) CreateDownloadURL(context.Context, *connect.Request[hubv1.CreateDownloadURLRequest]) (*connect.Response[hubv1.CreateDownloadURLResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.downloadErr != nil {
		return nil, s.downloadErr
	}
	return connect.NewResponse(s.downloadResp), nil
}

func (s *storageStub) ListAttachments(_ context.Context, req *connect.Request[hubv1.ListAttachmentsRequest]) (*connect.Response[hubv1.ListAttachmentsResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listReq = req.Msg
	if s.listErr != nil {
		return nil, s.listErr
	}
	return connect.NewResponse(s.listResp), nil
}

func (s *storageStub) DeleteAttachment(_ context.Context, req *connect.Request[hubv1.DeleteAttachmentRequest]) (*connect.Response[hubv1.DeleteAttachmentResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteReq = req.Msg
	if s.deleteErr != nil {
		return nil, s.deleteErr
	}
	return connect.NewResponse(s.deleteResp), nil
}

func (s *storageStub) GetStorageUsage(context.Context, *connect.Request[hubv1.GetStorageUsageRequest]) (*connect.Response[hubv1.GetStorageUsageResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usageErr != nil {
		return nil, s.usageErr
	}
	return connect.NewResponse(s.usageResp), nil
}

func newStorageTestClient(t *testing.T, stub *storageStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewStorageServiceHandler(stub))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := New(Config{BaseURL: server.URL, Store: &MemoryTokenStore{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client
}

func testSHA() string {
	sum := sha256.Sum256([]byte("payload"))
	return hex.EncodeToString(sum[:])
}

func TestAttachmentKindValue(t *testing.T) {
	cases := map[string]hubv1.AttachmentKind{
		"":                               hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		"user_upload":                    hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
		"ATTACHMENT_KIND_AGENT_ARTIFACT": hubv1.AttachmentKind_ATTACHMENT_KIND_AGENT_ARTIFACT,
		"tool_output":                    hubv1.AttachmentKind_ATTACHMENT_KIND_TOOL_OUTPUT,
		"checkpoint_diff":                hubv1.AttachmentKind_ATTACHMENT_KIND_CHECKPOINT_DIFF,
		"git_patch":                      hubv1.AttachmentKind_ATTACHMENT_KIND_GIT_PATCH,
		"git_bundle":                     hubv1.AttachmentKind_ATTACHMENT_KIND_GIT_BUNDLE,
	}
	for in, want := range cases {
		got, ok := AttachmentKindValue(in)
		if !ok || got != want {
			t.Errorf("AttachmentKindValue(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	if _, ok := AttachmentKindValue("bogus"); ok {
		t.Fatal("unknown kind accepted")
	}
}

func TestUploadStatusValue(t *testing.T) {
	if got, ok := UploadStatusValue("VERIFIED"); !ok || got != hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED {
		t.Fatalf("UploadStatusValue(VERIFIED) = %v, %v", got, ok)
	}
	if got, ok := UploadStatusValue("UPLOAD_STATUS_PENDING"); !ok || got != hubv1.UploadStatus_UPLOAD_STATUS_PENDING {
		t.Fatalf("UploadStatusValue(proto) = %v, %v", got, ok)
	}
	if got, ok := UploadStatusValue(""); !ok || got != hubv1.UploadStatus_UPLOAD_STATUS_UNSPECIFIED {
		t.Fatalf("UploadStatusValue(empty) = %v, %v", got, ok)
	}
	if _, ok := UploadStatusValue("nope"); ok {
		t.Fatal("unknown status accepted")
	}
}

func TestCreateUploadURLMapsTicket(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	stub := &storageStub{createResp: &hubv1.CreateUploadURLResponse{
		AttachmentId: "att-1",
		UploadUrl:    "https://objects.example/put/1",
		UploadHeaders: map[string]string{
			"Content-Type": "image/png",
			"x-amz-meta":   "v",
		},
		ExpiresAt: timestamppb.New(expires),
	}}
	client := newStorageTestClient(t, stub)

	ticket, err := client.CreateUploadURL(context.Background(), CreateUploadInput{
		WorkspaceID: "ws-1",
		SessionID:   "s-1",
		Filename:    "pixel.png",
		MimeType:    "image/png",
		SizeBytes:   120,
		SHA256:      strings.ToUpper(testSHA()),
		Kind:        "user_upload",
	})
	if err != nil {
		t.Fatalf("CreateUploadURL: %v", err)
	}
	if ticket.AttachmentID != "att-1" || ticket.URL != "https://objects.example/put/1" {
		t.Fatalf("ticket = %+v", ticket)
	}
	if ticket.Headers["Content-Type"] != "image/png" || ticket.Headers["x-amz-meta"] != "v" {
		t.Fatalf("headers = %+v", ticket.Headers)
	}
	if !ticket.ExpiresAt.Equal(expires) {
		t.Fatalf("expires = %v, want %v", ticket.ExpiresAt, expires)
	}
	req := stub.createReq
	if req.GetSha256() != strings.ToLower(testSHA()) {
		t.Fatalf("sha = %q, want lowercased", req.GetSha256())
	}
	if req.GetKind() != hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD {
		t.Fatalf("kind = %v", req.GetKind())
	}
	if req.GetSizeBytes() != 120 || req.GetFilename() != "pixel.png" || req.GetSessionId() != "s-1" {
		t.Fatalf("req = %+v", req)
	}
}

func TestCreateUploadURLValidates(t *testing.T) {
	client := newStorageTestClient(t, &storageStub{})
	cases := []CreateUploadInput{
		{Filename: "a", SHA256: testSHA()},
		{WorkspaceID: "ws", SHA256: testSHA()},
		{WorkspaceID: "ws", Filename: "a", SHA256: "short"},
		{WorkspaceID: "ws", Filename: "a", SHA256: testSHA(), SizeBytes: -1},
		{WorkspaceID: "ws", Filename: "a", SHA256: testSHA(), Kind: "bogus"},
	}
	for i, in := range cases {
		if _, err := client.CreateUploadURL(context.Background(), in); !errors.Is(err, ErrInvalidAttachment) {
			t.Errorf("case %d: err = %v, want ErrInvalidAttachment", i, err)
		}
	}
}

func TestListAttachmentsMapsMetadata(t *testing.T) {
	created := time.Now().UTC().Truncate(time.Second)
	verified := created.Add(time.Minute)
	quotaExpires := created.Add(24 * time.Hour)
	stub := &storageStub{listResp: &hubv1.ListAttachmentsResponse{
		TotalCount:    2,
		NextPageToken: "next",
		Attachments: []*hubv1.Attachment{
			{
				Id:             "att-1",
				WorkspaceId:    "ws-1",
				SessionId:      "s-1",
				Kind:           hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
				Filename:       "pixel.png",
				MimeType:       "image/png",
				SizeBytes:      120,
				Sha256:         testSHA(),
				StorageBackend: hubv1.StorageBackend_STORAGE_BACKEND_LOCAL,
				UploadStatus:   hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED,
				MetadataJson:   `{"a":"b"}`,
				VerifiedAt:     timestamppb.New(verified),
				ExpiresAt:      timestamppb.New(quotaExpires),
				CreatedAt:      timestamppb.New(created),
			},
		},
	}}
	client := newStorageTestClient(t, stub)

	page, err := client.ListAttachments(context.Background(), ListAttachmentsInput{
		WorkspaceID: "ws-1",
		SessionID:   "s-1",
		Kind:        "user_upload",
		PageSize:    0,
	})
	if err != nil {
		t.Fatalf("ListAttachments: %v", err)
	}
	if page.Total != 2 || page.NextPageToken != "next" || len(page.Attachments) != 1 {
		t.Fatalf("page = %+v", page)
	}
	got := page.Attachments[0]
	if got.ID != "att-1" || got.Kind != "user_upload" || got.StorageBackend != "local" || got.UploadStatus != "verified" {
		t.Fatalf("attachment = %+v", got)
	}
	if !got.IsImage() {
		t.Fatal("image attachment not recognized")
	}
	if got.SizeBytes != 120 || got.SHA256 != testSHA() {
		t.Fatalf("size/sha = %d/%s", got.SizeBytes, got.SHA256)
	}
	if !got.CreatedAt.Equal(created) || !got.VerifiedAt.Equal(verified) {
		t.Fatalf("timestamps = %v / %v", got.CreatedAt, got.VerifiedAt)
	}
	if stub.listReq.GetPageSize() != DefaultAttachmentPageSize {
		t.Fatalf("page size = %d", stub.listReq.GetPageSize())
	}
	if stub.listReq.GetKind() != hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD {
		t.Fatalf("kind filter = %v", stub.listReq.GetKind())
	}
}

func TestGetStorageUsageMaps(t *testing.T) {
	stub := &storageStub{usageResp: &hubv1.GetStorageUsageResponse{
		TotalBytes: 300, VerifiedCount: 2, PendingCount: 1, QuotaBytes: 500, OverQuota: false,
	}}
	client := newStorageTestClient(t, stub)
	usage, err := client.GetStorageUsage(context.Background(), "ws-1")
	if err != nil {
		t.Fatalf("GetStorageUsage: %v", err)
	}
	if usage.TotalBytes != 300 || usage.VerifiedCount != 2 || usage.PendingCount != 1 || usage.QuotaBytes != 500 {
		t.Fatalf("usage = %+v", usage)
	}
	if !usage.HasQuota() {
		t.Fatal("HasQuota false for finite quota")
	}
	if usage.OverQuota {
		t.Fatal("OverQuota true unexpectedly")
	}
}

func TestConfirmDownloadDelete(t *testing.T) {
	stub := &storageStub{
		confirmResp: &hubv1.ConfirmUploadResponse{Attachment: &hubv1.Attachment{
			Id: "att-1", Filename: "pixel.png", MimeType: "image/png",
			UploadStatus: hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED,
		}},
		downloadResp: &hubv1.CreateDownloadURLResponse{
			DownloadUrl: "https://objects.example/get/1",
			Attachment:  &hubv1.Attachment{Id: "att-1", Filename: "pixel.png"},
		},
		deleteResp: &hubv1.DeleteAttachmentResponse{AttachmentId: "att-1", Deleted: true},
	}
	client := newStorageTestClient(t, stub)

	att, err := client.ConfirmUpload(context.Background(), "ws-1", "att-1", "key-1")
	if err != nil || att.ID != "att-1" || att.UploadStatus != "verified" {
		t.Fatalf("ConfirmUpload = %+v, %v", att, err)
	}
	if stub.confirmReq.GetIdempotencyKey() != "key-1" {
		t.Fatalf("confirm key = %q", stub.confirmReq.GetIdempotencyKey())
	}

	ticket, err := client.CreateDownloadURL(context.Background(), "ws-1", "att-1")
	if err != nil || ticket.URL != "https://objects.example/get/1" || ticket.Attachment.Filename != "pixel.png" {
		t.Fatalf("CreateDownloadURL = %+v, %v", ticket, err)
	}

	res, err := client.DeleteAttachment(context.Background(), "ws-1", "att-1", "key-2")
	if err != nil || !res.Deleted || res.AlreadyDeleted || res.AttachmentID != "att-1" {
		t.Fatalf("DeleteAttachment = %+v, %v", res, err)
	}
}

func TestStorageErrorMapping(t *testing.T) {
	stub := &storageStub{
		listErr: connect.NewError(connect.CodePermissionDenied, errors.New("denied")),
	}
	client := newStorageTestClient(t, stub)
	_, err := client.ListAttachments(context.Background(), ListAttachmentsInput{WorkspaceID: "ws-1"})
	if !IsPermissionDenied(err) {
		t.Fatalf("err = %v, want permission denied", err)
	}

	stub.listErr = connect.NewError(connect.CodeNotFound, errors.New("missing"))
	_, err = client.ListAttachments(context.Background(), ListAttachmentsInput{WorkspaceID: "ws-1"})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

func TestPutObjectSendsHeadersWithoutCredentials(t *testing.T) {
	var (
		mu      sync.Mutex
		method  string
		path    string
		headers http.Header
		body    []byte
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		method, path, headers = r.Method, r.URL.Path, r.Header.Clone()
		mu.Unlock()
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := New(Config{BaseURL: "http://hub.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("png-bytes")
	err = client.PutObject(context.Background(), server.URL+"/objects/pixel.png", map[string]string{
		"Content-Type":   "image/png",
		"Authorization":  "Bearer should-not-leak",
		"Cookie":         "session=secret",
		"Content-Length": "999",
	}, data)
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if method != http.MethodPut || path != "/objects/pixel.png" {
		t.Fatalf("method/path = %s %s", method, path)
	}
	if headers.Get("Content-Type") != "image/png" {
		t.Fatalf("content type = %q", headers.Get("Content-Type"))
	}
	if headers.Get("Authorization") != "" || headers.Get("Cookie") != "" {
		t.Fatalf("credentials leaked: auth=%q cookie=%q", headers.Get("Authorization"), headers.Get("Cookie"))
	}
	if got := headers.Get("Content-Length"); got != "9" {
		t.Fatalf("content length = %q, want actual 9", got)
	}
	if !bytes.Equal(body, data) {
		t.Fatalf("body = %q", body)
	}
}

func TestPutObjectRejectsFailureAndBadURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer server.Close()
	client, err := New(Config{BaseURL: "http://hub.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.PutObject(context.Background(), server.URL+"/objects/x", nil, []byte("x")); err == nil {
		t.Fatal("PutObject accepted a 403")
	}
	if err := client.PutObject(context.Background(), "ftp://nope/x", nil, []byte("x")); !errors.Is(err, ErrInvalidAttachment) {
		t.Fatalf("bad URL err = %v", err)
	}
}

func TestGetObjectLimitAndNoAuth(t *testing.T) {
	var sawAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer server.Close()
	client, err := New(Config{BaseURL: "http://hub.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.GetObject(context.Background(), server.URL+"/objects/x", 4)
	if !errors.Is(err, ErrObjectTooLarge) {
		t.Fatalf("limit err = %v, want ErrObjectTooLarge", err)
	}
	if got != nil {
		t.Fatalf("got bytes on error: %q", got)
	}
	got, err = client.GetObject(context.Background(), server.URL+"/objects/x", 16)
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if string(got) != "0123456789" {
		t.Fatalf("bytes = %q", got)
	}
	if sawAuth != "" {
		t.Fatalf("download sent Authorization %q", sawAuth)
	}
}

func TestListMessagesMapsAndValidates(t *testing.T) {
	// ListMessages is served by HubControlService; a stub is unnecessary here
	// because the mapping is exercised through the view/app gates. This test
	// only pins the request validation contract.
	client, err := New(Config{BaseURL: "http://hub.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListMessages(context.Background(), ListMessagesInput{}); !errors.Is(err, ErrInvalidAttachment) {
		t.Fatalf("empty session err = %v", err)
	}
	if _, err := client.ListMessages(context.Background(), ListMessagesInput{SessionID: "s", Limit: -1}); !errors.Is(err, ErrInvalidAttachment) {
		t.Fatalf("negative limit err = %v", err)
	}
	if _, err := client.ListMessages(context.Background(), ListMessagesInput{SessionID: "s", Direction: "sideways"}); !errors.Is(err, ErrInvalidAttachment) {
		t.Fatalf("bad direction err = %v", err)
	}
}
