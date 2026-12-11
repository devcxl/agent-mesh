package views

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
)

func filesState() app.FilesState {
	return app.FilesState{
		Source: app.SourceLive,
		Total:  2,
		Items: []hubclient.Attachment{
			{
				ID: "att-1", SessionID: "s1", Filename: "pixel.png", MimeType: "image/png",
				SizeBytes: 120, UploadStatus: "verified", CreatedAt: time.Now().Add(-5 * time.Minute),
			},
			{
				ID: "att-2", Filename: "report.pdf", MimeType: "application/pdf",
				SizeBytes: 2048, UploadStatus: "pending", CreatedAt: time.Now().Add(-time.Hour),
			},
		},
		Usage:       hubclient.StorageUsage{TotalBytes: 2168, VerifiedCount: 1, PendingCount: 1, QuotaBytes: 4096},
		UsageLoaded: true,
		Filter:      app.FileFilterAll,
	}
}

func filesShell(st app.State, actions *fakeActions) (*Shell, *ui.Tester) {
	shell := &Shell{State: func() app.State { return st }, Actions: actions}
	return shell, ui.NewTester(shell.View, 1600, 900)
}

func TestFilesViewRendersListUsageAndFilters(t *testing.T) {
	st := readyState()
	st.Tab = app.TabFiles
	st.Files = filesState()
	st.Sessions.Items = []hubclient.SessionSummary{{ID: "s1", Title: "Fix login", TaskID: "task-1"}}
	actions := &fakeActions{}
	_, tt := filesShell(st, actions)
	tt.Frame()

	for _, want := range []string{
		"pixel.png", "image/png", "report.pdf", "application/pdf",
		"Verified", "Pending", "Fix login", "Storage", "2.1 KB", "4.0 KB", "1 verified · 1 pending",
		"Upload file", "All", "Images", "Documents",
	} {
		if !tt.HasText(want) {
			t.Errorf("missing files text %q; texts=%v", want, tt.Texts())
		}
	}
	if err := tt.Click("Images"); err != nil {
		t.Fatalf("click Images filter: %v", err)
	}
	if actions.filesFilter != "images" {
		t.Fatalf("filter = %q", actions.filesFilter)
	}
	if err := tt.Click("Upload file"); err != nil {
		t.Fatalf("click upload: %v", err)
	}
	if actions.filesUploads != 1 {
		t.Fatalf("upload calls = %d", actions.filesUploads)
	}
	// Preview is offered for images only.
	clickRole(t, tt, ui.RoleButton, "Preview pixel.png")
	if _, ok := tt.AccessByRole(ui.RoleButton, "Preview report.pdf"); ok {
		t.Fatal("preview offered for a non-image")
	}
}

func TestFilesViewDeleteConfirmation(t *testing.T) {
	st := readyState()
	st.Tab = app.TabFiles
	st.Files = filesState()
	st.Files.DeleteConfirm = "att-1"
	actions := &fakeActions{}
	_, tt := filesShell(st, actions)
	tt.Frame()
	if !tt.HasText(`Delete "pixel.png"?`) {
		t.Fatalf("delete confirmation missing; texts=%v", tt.Texts())
	}
	clickRole(t, tt, ui.RoleButton, "Delete file pixel.png")
	if actions.filesDeleteOK != 1 {
		t.Fatalf("confirm calls = %d", actions.filesDeleteOK)
	}
	if err := tt.Click("Cancel"); err != nil {
		t.Fatalf("cancel delete: %v", err)
	}
	if actions.filesDeleteNo != 1 {
		t.Fatalf("cancel calls = %d", actions.filesDeleteNo)
	}
}

func TestFilesViewEmptyLoadingAndErrorStates(t *testing.T) {
	st := readyState()
	st.Tab = app.TabFiles
	st.Files = app.FilesState{Filter: app.FileFilterAll, Loading: true}
	_, tt := filesShell(st, &fakeActions{})
	tt.Frame()
	if !tt.HasText("Loading files…") {
		t.Fatalf("loading state missing; texts=%v", tt.Texts())
	}

	st.Files.Loading = false
	_, tt = filesShell(st, &fakeActions{})
	tt.Frame()
	if !tt.HasText("No files in this workspace yet.") {
		t.Fatalf("empty state missing; texts=%v", tt.Texts())
	}

	st.Files = filesState()
	st.Files.Items = nil
	st.Files.Filter = app.FileFilterDocuments
	_, tt = filesShell(st, &fakeActions{})
	tt.Frame()
	if !tt.HasText("No files match this filter.") {
		t.Fatalf("filtered empty state missing; texts=%v", tt.Texts())
	}

	st.Files = filesState()
	st.Files.Err = "Loading files failed: boom"
	st.Files.Notice = "Uploaded \"pixel.png\""
	_, tt = filesShell(st, &fakeActions{})
	tt.Frame()
	if !tt.HasText("Loading files failed: boom") || !tt.HasText("Uploaded \"pixel.png\"") {
		t.Fatalf("error/notice missing; texts=%v", tt.Texts())
	}
}

func TestFilesViewPreviewModal(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: 0xff, A: 0xff})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	st := readyState()
	st.Tab = app.TabFiles
	st.Files = filesState()
	st.Preview = &app.AttachmentPreview{
		Attachment: hubclient.Attachment{ID: "att-1", Filename: "pixel.png", MimeType: "image/png", SizeBytes: int64(buf.Len())},
		Data:       buf.Bytes(),
		Image:      true,
	}
	actions := &fakeActions{}
	_, tt := filesShell(st, actions)
	tt.Frame()
	if !tt.HasText("pixel.png") || !tt.HasText("Close") {
		t.Fatalf("preview modal missing; texts=%v", tt.Texts())
	}
	if err := tt.Click("Close"); err != nil {
		t.Fatalf("close preview: %v", err)
	}
	if actions.filesClosed != 1 {
		t.Fatalf("close calls = %d", actions.filesClosed)
	}
}

func TestSessionViewRendersAttachmentMetadata(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Attachments = map[string]hubclient.Attachment{
		"att-1": {
			ID: "att-1", Filename: "pixel.png", MimeType: "image/png", SizeBytes: 120,
			UploadStatus: "verified",
		},
	}
	actions := &fakeActions{}
	_, tt := filesShell(st, actions)
	tt.Frame()
	for _, want := range []string{"pixel.png", "image/png · 120 B", "Verified", "Download", "Preview"} {
		if !tt.HasText(want) {
			t.Errorf("missing attachment text %q; texts=%v", want, tt.Texts())
		}
	}
	clickRole(t, tt, ui.RoleButton, "Download pixel.png")
	if actions.filesDownload != "att-1" {
		t.Fatalf("download id = %q", actions.filesDownload)
	}
	clickRole(t, tt, ui.RoleButton, "Preview pixel.png")
	if actions.filesPreview != "att-1" {
		t.Fatalf("preview id = %q", actions.filesPreview)
	}
}

func TestSessionViewAttachmentFallbackWithoutMetadata(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	// No Attachments map: the block must show the id, not a fabricated name.
	st.Session.Attachments = nil
	_, tt := filesShell(st, &fakeActions{})
	tt.Frame()
	if !tt.HasText("Attachment att-1") {
		t.Fatalf("fallback missing; texts=%v", tt.Texts())
	}
}

func TestSessionViewLoadOlderButton(t *testing.T) {
	st := readyState()
	st.Tab = app.TabSessions
	st.Session = sessionState()
	st.Session.Blocks = []sessions.Block{
		{ID: "b1", MessageID: "m1", SeqIndex: 0, Type: sessions.BlockText, Role: "assistant", Content: "hi"},
	}
	actions := &fakeActions{}
	_, tt := filesShell(st, actions)
	tt.Frame()
	if err := tt.Click("Load older messages"); err != nil {
		t.Fatalf("click load older: %v", err)
	}
	if actions.olderLoaded != 1 {
		t.Fatalf("load older calls = %d", actions.olderLoaded)
	}

	st.Session.HistoryExhausted = true
	_, tt = filesShell(st, &fakeActions{})
	tt.Frame()
	if !tt.HasText("No older messages") {
		t.Fatalf("exhausted state missing; texts=%v", tt.Texts())
	}
}
