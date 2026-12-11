package platform

import (
	"fmt"
	"os"
	"strings"

	"github.com/egoist/mygo"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// FileDialogs implements the desktop application's file picker/save seam with
// MyGo's native dialogs. The app may call it from a background goroutine:
// MyGo posts the dialog to the main thread and blocks the caller until the
// user answers.
type FileDialogs struct{}

// PickUploadFile opens a native open dialog filtered to the types the desktop
// can upload and preview. A cancelled dialog returns "", nil.
func (FileDialogs) PickUploadFile() (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Title: i18n.T("files.upload"),
		Filters: []mygo.FileFilter{
			{Name: i18n.T("files.filter.images"), MIMETypes: []string{"image/png", "image/jpeg", "image/gif"}},
			{Name: i18n.T("files.filter.documents"), Extensions: []string{"pdf", "txt", "md", "csv", "json", "yaml", "yml", "xml", "zip"}},
		},
	})
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return "", nil
	}
	return strings.TrimSpace(paths[0]), nil
}

// SaveAttachment asks where to write the downloaded bytes and writes them with
// owner-only permissions. A cancelled dialog returns "", nil and writes
// nothing.
func (FileDialogs) SaveAttachment(suggestedName string, data []byte) (string, error) {
	path, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
		Title:       i18n.T("files.action.download"),
		DefaultPath: strings.TrimSpace(suggestedName),
	})
	if err != nil {
		return "", err
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("desktop platform: write attachment: %w", err)
	}
	return path, nil
}
