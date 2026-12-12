package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

type fakeFilesAPI struct {
	mu sync.Mutex

	list     hubclient.AttachmentPage
	listErr  error
	usage    hubclient.StorageUsage
	usageErr error

	upload      hubclient.UploadTicket
	uploadErr   error
	uploadInput []hubclient.CreateUploadInput
	putErr      error
	puts        []putCall

	confirm      hubclient.Attachment
	confirmErr   error
	confirmCalls []string

	download     hubclient.DownloadTicket
	downloadErr  error
	downloadIDs  []string
	object       []byte
	getErr       error
	getLimits    []int64
	deleteErr    error
	deleteCalls  []string
	putCallCount int
}

type putCall struct {
	url     string
	headers map[string]string
	data    []byte
}

func (f *fakeFilesAPI) ListAttachments(context.Context, hubclient.ListAttachmentsInput) (hubclient.AttachmentPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return hubclient.AttachmentPage{}, f.listErr
	}
	return f.list, nil
}

func (f *fakeFilesAPI) GetStorageUsage(context.Context, string) (hubclient.StorageUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usageErr != nil {
		return hubclient.StorageUsage{}, f.usageErr
	}
	return f.usage, nil
}

func (f *fakeFilesAPI) CreateUploadURL(_ context.Context, in hubclient.CreateUploadInput) (hubclient.UploadTicket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadInput = append(f.uploadInput, in)
	if f.uploadErr != nil {
		return hubclient.UploadTicket{}, f.uploadErr
	}
	return f.upload, nil
}

func (f *fakeFilesAPI) PutObject(_ context.Context, rawURL string, headers map[string]string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putCallCount++
	f.puts = append(f.puts, putCall{url: rawURL, headers: headers, data: append([]byte(nil), data...)})
	return f.putErr
}

func (f *fakeFilesAPI) ConfirmUpload(_ context.Context, workspaceID, attachmentID, key string) (hubclient.Attachment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.confirmCalls = append(f.confirmCalls, attachmentID)
	if f.confirmErr != nil {
		return hubclient.Attachment{}, f.confirmErr
	}
	out := f.confirm
	if out.ID == "" {
		out.ID = attachmentID
	}
	return out, nil
}

func (f *fakeFilesAPI) CreateDownloadURL(_ context.Context, _, attachmentID string) (hubclient.DownloadTicket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downloadIDs = append(f.downloadIDs, attachmentID)
	if f.downloadErr != nil {
		return hubclient.DownloadTicket{}, f.downloadErr
	}
	return f.download, nil
}

func (f *fakeFilesAPI) GetObject(_ context.Context, _ string, limit int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getLimits = append(f.getLimits, limit)
	if f.getErr != nil {
		return nil, f.getErr
	}
	return append([]byte(nil), f.object...), nil
}

func (f *fakeFilesAPI) DeleteAttachment(_ context.Context, _, attachmentID, _ string) (hubclient.DeleteAttachmentResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls = append(f.deleteCalls, attachmentID)
	if f.deleteErr != nil {
		return hubclient.DeleteAttachmentResult{}, f.deleteErr
	}
	return hubclient.DeleteAttachmentResult{AttachmentID: attachmentID, Deleted: true}, nil
}

// UploadAttachment mirrors the real client's reserve → PUT → confirm flow so
// composer tests exercise the same path.
func (f *fakeFilesAPI) UploadAttachment(ctx context.Context, in hubclient.AttachmentUploadInput) (hubclient.Attachment, error) {
	ticket, err := f.CreateUploadURL(ctx, hubclient.CreateUploadInput{
		WorkspaceID:    in.WorkspaceID,
		SessionID:      in.SessionID,
		Filename:       in.Filename,
		MimeType:       in.MimeType,
		SizeBytes:      in.SizeBytes,
		SHA256:         in.SHA256,
		Kind:           hubclient.AttachmentKindUserUpload,
		IdempotencyKey: in.IdempotencyKey,
	})
	if err != nil {
		return hubclient.Attachment{}, err
	}
	if !ticket.AlreadyVerified {
		if err := f.PutObject(ctx, ticket.URL, ticket.Headers, in.Data); err != nil {
			return hubclient.Attachment{}, err
		}
	}
	return f.ConfirmUpload(ctx, in.WorkspaceID, ticket.AttachmentID, in.IdempotencyKey)
}

type fakeFileDialogs struct {
	mu       sync.Mutex
	pick     string
	pickErr  error
	cancel   bool
	saveErr  error
	saved    map[string][]byte
	savePath string
}

func (d *fakeFileDialogs) PickUploadFile() (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pick, d.pickErr
}

func (d *fakeFileDialogs) SaveAttachment(name string, data []byte) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.saveErr != nil {
		return "", d.saveErr
	}
	if d.cancel {
		return "", nil
	}
	if d.saved == nil {
		d.saved = map[string][]byte{}
	}
	if d.savePath == "" {
		d.savePath = "/tmp/" + name
	}
	d.saved[d.savePath] = append([]byte(nil), data...)
	return d.savePath, nil
}

func newFilesTestApp(t *testing.T, api *fakeFilesAPI, dialogs *fakeFileDialogs) *App {
	t.Helper()
	a := New(Options{
		Files:   api,
		Dialogs: dialogs,
		Now:     func() time.Time { return time.Unix(1_700_000_000, 0) },
	})
	a.mu.Lock()
	a.state.Phase = PhaseReady
	a.state.CurrentWorkspace = "ws-1"
	a.mu.Unlock()
	return a
}

func testAttachment(id, name, mimeType string, size int64) hubclient.Attachment {
	return hubclient.Attachment{
		ID:           id,
		WorkspaceID:  "ws-1",
		Filename:     name,
		MimeType:     mimeType,
		SizeBytes:    size,
		UploadStatus: "verified",
		CreatedAt:    time.Unix(1_700_000_000, 0),
	}
}

func writeTempFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return path
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: 0xff, A: 0xff})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestRefreshFilesLoadsListAndUsage(t *testing.T) {
	api := &fakeFilesAPI{
		list: hubclient.AttachmentPage{
			Attachments: []hubclient.Attachment{testAttachment("a1", "pixel.png", "image/png", 120)},
			Total:       1,
		},
		usage: hubclient.StorageUsage{TotalBytes: 120, VerifiedCount: 1, QuotaBytes: 500},
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})

	if err := a.RefreshFiles(context.Background()); err != nil {
		t.Fatalf("RefreshFiles: %v", err)
	}
	st := a.State()
	if len(st.Files.Items) != 1 || st.Files.Total != 1 || st.Files.Source != SourceLive {
		t.Fatalf("files = %+v", st.Files)
	}
	if !st.Files.UsageLoaded || st.Files.Usage.TotalBytes != 120 {
		t.Fatalf("usage = %+v", st.Files.Usage)
	}
}

func TestRefreshFilesUsageFailureKeepsList(t *testing.T) {
	api := &fakeFilesAPI{
		list:     hubclient.AttachmentPage{Attachments: []hubclient.Attachment{testAttachment("a1", "x", "text/plain", 1)}, Total: 1},
		usageErr: errors.New("usage down"),
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.RefreshFiles(context.Background()); err != nil {
		t.Fatalf("RefreshFiles: %v", err)
	}
	st := a.State()
	if len(st.Files.Items) != 1 || st.Files.UsageLoaded {
		t.Fatalf("files = %+v", st.Files)
	}
}

func TestRefreshFilesListError(t *testing.T) {
	api := &fakeFilesAPI{listErr: errors.New("hub down")}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.RefreshFiles(context.Background()); err == nil {
		t.Fatal("RefreshFiles succeeded despite a list error")
	}
	st := a.State()
	if st.Files.Loading || !strings.Contains(st.Files.Err, "Loading files failed") {
		t.Fatalf("files = %+v", st.Files)
	}
}

func TestUploadFileCreateURLError(t *testing.T) {
	path := writeTempFile(t, "pixel.png", []byte("data"))
	api := &fakeFilesAPI{uploadErr: errors.New("quota exceeded")}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.UploadFile(path); err == nil {
		t.Fatal("UploadFile succeeded despite CreateUploadURL failure")
	}
	if api.putCallCount != 0 || len(api.confirmCalls) != 0 {
		t.Fatalf("put=%d confirm=%d after CreateUploadURL failure", api.putCallCount, len(api.confirmCalls))
	}
	if st := a.State(); st.Files.Uploading || !strings.Contains(st.Files.Err, "Upload failed") {
		t.Fatalf("files = %+v", st.Files)
	}
}

func TestUploadFileComputesDigestAndConfirms(t *testing.T) {
	data := []byte("PNG-fake-bytes")
	path := writeTempFile(t, "pixel.png", data)
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])

	api := &fakeFilesAPI{
		upload: hubclient.UploadTicket{
			AttachmentID: "att-new",
			URL:          "https://objects.example/put",
			Headers:      map[string]string{"Content-Type": "image/png"},
		},
		confirm: hubclient.Attachment{ID: "att-new", Filename: "pixel.png", UploadStatus: "verified"},
		list: hubclient.AttachmentPage{
			Attachments: []hubclient.Attachment{testAttachment("att-new", "pixel.png", "image/png", int64(len(data)))},
			Total:       1,
		},
		usage: hubclient.StorageUsage{TotalBytes: int64(len(data)), VerifiedCount: 1, QuotaBytes: 1024},
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})

	if err := a.UploadFile(path); err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if len(api.uploadInput) != 1 {
		t.Fatalf("upload inputs = %d", len(api.uploadInput))
	}
	in := api.uploadInput[0]
	if in.SHA256 != sha || in.SizeBytes != int64(len(data)) || in.MimeType != "image/png" {
		t.Fatalf("upload input = %+v", in)
	}
	if in.Kind != hubclient.AttachmentKindUserUpload || in.Filename != "pixel.png" {
		t.Fatalf("kind/filename = %q/%q", in.Kind, in.Filename)
	}
	if len(api.puts) != 1 || !bytes.Equal(api.puts[0].data, data) || api.puts[0].url != "https://objects.example/put" {
		t.Fatalf("puts = %+v", api.puts)
	}
	if api.puts[0].headers["Content-Type"] != "image/png" {
		t.Fatalf("headers = %+v", api.puts[0].headers)
	}
	if len(api.confirmCalls) != 1 || api.confirmCalls[0] != "att-new" {
		t.Fatalf("confirm calls = %+v", api.confirmCalls)
	}
	st := a.State()
	if st.Files.Uploading || st.Files.Err != "" || !strings.Contains(st.Files.Notice, "pixel.png") {
		t.Fatalf("state = %+v", st.Files)
	}
	if len(st.Files.Items) != 1 || st.Files.Usage.TotalBytes != int64(len(data)) {
		t.Fatalf("refreshed files = %+v", st.Files)
	}
}

func TestUploadFileSkipsPutWhenAlreadyVerified(t *testing.T) {
	path := writeTempFile(t, "pixel.png", []byte("x"))
	api := &fakeFilesAPI{
		upload:  hubclient.UploadTicket{AttachmentID: "att-new", AlreadyVerified: true},
		confirm: hubclient.Attachment{ID: "att-new"},
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.UploadFile(path); err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if api.putCallCount != 0 {
		t.Fatalf("PutObject called %d times for an already verified upload", api.putCallCount)
	}
	if len(api.confirmCalls) != 1 {
		t.Fatalf("confirm calls = %+v", api.confirmCalls)
	}
}

func TestUploadFileRejectsUnsupportedAndEmpty(t *testing.T) {
	api := &fakeFilesAPI{}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})

	exe := writeTempFile(t, "malware.exe", []byte{0x4d, 0x5a, 0x00, 0x01})
	if err := a.UploadFile(exe); err == nil {
		t.Fatal("UploadFile accepted an unsupported type")
	}
	if len(api.uploadInput) != 0 || api.putCallCount != 0 {
		t.Fatalf("RPCs ran for a rejected file: %+v", api.uploadInput)
	}

	empty := writeTempFile(t, "empty.png", nil)
	if err := a.UploadFile(empty); err == nil {
		t.Fatal("UploadFile accepted an empty file")
	}
	if !strings.Contains(a.State().Files.Err, "empty") {
		t.Fatalf("error = %q", a.State().Files.Err)
	}
}

func TestUploadFilePutError(t *testing.T) {
	path := writeTempFile(t, "pixel.png", []byte("data"))
	api := &fakeFilesAPI{
		upload: hubclient.UploadTicket{AttachmentID: "att", URL: "https://objects.example/put"},
		putErr: errors.New("network down"),
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.UploadFile(path); err == nil {
		t.Fatal("UploadFile succeeded despite a PUT failure")
	}
	st := a.State()
	if st.Files.Uploading || st.Files.UploadName != "" {
		t.Fatalf("upload spinner not cleared: %+v", st.Files)
	}
	if !strings.Contains(st.Files.Err, "Upload failed") {
		t.Fatalf("error = %q", st.Files.Err)
	}
	if len(api.confirmCalls) != 0 {
		t.Fatal("confirm ran after a failed PUT")
	}
}

func TestPickAndUploadFileUsesDialogs(t *testing.T) {
	path := writeTempFile(t, "pixel.png", []byte("data"))
	api := &fakeFilesAPI{
		upload:  hubclient.UploadTicket{AttachmentID: "att", URL: "https://objects.example/put"},
		confirm: hubclient.Attachment{ID: "att"},
	}
	dialogs := &fakeFileDialogs{pick: path}
	a := newFilesTestApp(t, api, dialogs)
	a.PickAndUploadFile()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st := a.State(); !st.Files.Uploading && strings.Contains(st.Files.Notice, "pixel.png") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("upload through the picker did not complete: %+v", a.State().Files)
}

func TestDownloadAttachmentSavesChosenBytes(t *testing.T) {
	data := []byte("file-bytes")
	api := &fakeFilesAPI{
		download: hubclient.DownloadTicket{
			URL:        "https://objects.example/get",
			Attachment: testAttachment("a1", "pixel.png", "image/png", int64(len(data))),
		},
		object: data,
	}
	dialogs := &fakeFileDialogs{savePath: filepath.Join(t.TempDir(), "chosen.png")}
	a := newFilesTestApp(t, api, dialogs)
	if err := a.DownloadAttachment("a1"); err != nil {
		t.Fatalf("DownloadAttachment: %v", err)
	}
	if !bytes.Equal(dialogs.saved[dialogs.savePath], data) {
		t.Fatalf("saved bytes = %q", dialogs.saved[dialogs.savePath])
	}
	st := a.State()
	if st.Files.DownloadingID != "" || !strings.Contains(st.Files.Notice, "chosen.png") {
		t.Fatalf("state = %+v", st.Files)
	}
	if len(api.getLimits) != 1 || api.getLimits[0] != int64(len(data))+1 {
		t.Fatalf("get limits = %+v", api.getLimits)
	}
}

func TestDownloadAttachmentCancelWritesNothing(t *testing.T) {
	api := &fakeFilesAPI{
		download: hubclient.DownloadTicket{Attachment: testAttachment("a1", "pixel.png", "image/png", 4)},
		object:   []byte("data"),
	}
	dialogs := &fakeFileDialogs{cancel: true}
	a := newFilesTestApp(t, api, dialogs)
	if err := a.DownloadAttachment("a1"); err != nil {
		t.Fatalf("DownloadAttachment: %v", err)
	}
	if len(dialogs.saved) != 0 {
		t.Fatalf("cancel wrote %d files", len(dialogs.saved))
	}
	if !strings.Contains(a.State().Files.Notice, "cancelled") {
		t.Fatalf("notice = %q", a.State().Files.Notice)
	}
}

func TestDownloadAttachmentErrors(t *testing.T) {
	api := &fakeFilesAPI{downloadErr: errors.New("gone")}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.DownloadAttachment("a1"); err == nil {
		t.Fatal("DownloadAttachment succeeded despite URL failure")
	}
	if !strings.Contains(a.State().Files.Err, "Download failed") {
		t.Fatalf("error = %q", a.State().Files.Err)
	}
}

func TestDeleteAttachmentRemovesRowAndRefreshes(t *testing.T) {
	api := &fakeFilesAPI{
		list: hubclient.AttachmentPage{Attachments: []hubclient.Attachment{testAttachment("a1", "gone.png", "image/png", 1)}, Total: 1},
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.RefreshFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	api.list = hubclient.AttachmentPage{}
	api.mu.Unlock()

	a.RequestDeleteAttachment("a1")
	if got := a.State().Files.DeleteConfirm; got != "a1" {
		t.Fatalf("delete confirm = %q", got)
	}
	if err := a.DeleteAttachment("a1"); err != nil {
		t.Fatalf("DeleteAttachment: %v", err)
	}
	if len(api.deleteCalls) != 1 || api.deleteCalls[0] != "a1" {
		t.Fatalf("delete calls = %+v", api.deleteCalls)
	}
	st := a.State()
	if len(st.Files.Items) != 0 || st.Files.Total != 0 || st.Files.DeleteConfirm != "" {
		t.Fatalf("state = %+v", st.Files)
	}
	if !strings.Contains(st.Files.Notice, "gone.png") {
		t.Fatalf("notice = %q", st.Files.Notice)
	}
}

func TestDeleteAttachmentErrorKeepsRow(t *testing.T) {
	api := &fakeFilesAPI{
		list:      hubclient.AttachmentPage{Attachments: []hubclient.Attachment{testAttachment("a1", "gone.png", "image/png", 1)}, Total: 1},
		deleteErr: errors.New("denied"),
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.RefreshFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteAttachment("a1"); err == nil {
		t.Fatal("DeleteAttachment succeeded despite an error")
	}
	st := a.State()
	if len(st.Files.Items) != 1 {
		t.Fatalf("row removed after failure: %+v", st.Files.Items)
	}
	if !strings.Contains(st.Files.Err, "Delete failed") {
		t.Fatalf("error = %q", st.Files.Err)
	}
}

func TestPreviewAttachmentImageAndNonImage(t *testing.T) {
	pngData := testPNG(t)
	api := &fakeFilesAPI{
		download: hubclient.DownloadTicket{
			URL:        "https://objects.example/get",
			Attachment: testAttachment("a1", "pixel.png", "image/png", int64(len(pngData))),
		},
		object: pngData,
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.PreviewAttachment("a1"); err != nil {
		t.Fatalf("PreviewAttachment: %v", err)
	}
	st := a.State()
	if st.Preview == nil || !st.Preview.Image || st.Preview.Err != "" {
		t.Fatalf("preview = %+v", st.Preview)
	}
	if !bytes.Equal(st.Preview.Data, pngData) {
		t.Fatal("preview bytes differ")
	}
	a.ClosePreview()
	if a.State().Preview != nil {
		t.Fatal("ClosePreview left the modal open")
	}

	text := []byte("hello")
	api.mu.Lock()
	api.download.Attachment = testAttachment("a2", "notes.txt", "text/plain", int64(len(text)))
	api.object = text
	api.mu.Unlock()
	if err := a.PreviewAttachment("a2"); err != nil {
		t.Fatalf("PreviewAttachment(text): %v", err)
	}
	st = a.State()
	if st.Preview == nil || st.Preview.Image {
		t.Fatalf("text preview = %+v", st.Preview)
	}
}

func TestPreviewAttachmentDecodeFailure(t *testing.T) {
	bad := []byte("not-a-png")
	api := &fakeFilesAPI{
		download: hubclient.DownloadTicket{Attachment: testAttachment("a1", "bad.png", "image/png", int64(len(bad)))},
		object:   bad,
	}
	a := newFilesTestApp(t, api, &fakeFileDialogs{})
	if err := a.PreviewAttachment("a1"); err != nil {
		t.Fatalf("PreviewAttachment: %v", err)
	}
	st := a.State()
	if st.Preview == nil || st.Preview.Image || st.Preview.Err == "" {
		t.Fatalf("preview = %+v", st.Preview)
	}
}

func TestFilesFilterVisible(t *testing.T) {
	files := FilesState{
		Filter: FileFilterImages,
		Items: []hubclient.Attachment{
			testAttachment("a1", "pixel.png", "image/png", 1),
			testAttachment("a2", "doc.pdf", "application/pdf", 1),
		},
	}
	visible := files.Visible()
	if len(visible) != 1 || visible[0].ID != "a1" {
		t.Fatalf("images visible = %+v", visible)
	}
	a := newFilesTestApp(t, &fakeFilesAPI{}, &fakeFileDialogs{})
	a.SetFilesFilter("documents")
	if got := a.State().Files.Filter; got != FileFilterDocuments {
		t.Fatalf("filter = %q", got)
	}
}
