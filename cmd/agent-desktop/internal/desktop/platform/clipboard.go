package platform

import "github.com/egoist/mygo"

// ReadClipboardImage returns PNG bytes from the clipboard, or nil when the
// clipboard has no image.
func ReadClipboardImage() []byte {
	return mygo.Clipboard.ReadImage()
}

// WriteClipboardImage writes PNG bytes to the clipboard.
func WriteClipboardImage(png []byte) error {
	return mygo.Clipboard.WriteImage(png)
}

// OpenFiles shows the native file picker. It returns the chosen paths.
func OpenFiles(title string, filters []string) ([]string, error) {
	opts := mygo.OpenDialogOptions{Title: title}
	if len(filters) > 0 {
		opts.Filters = []mygo.FileFilter{{Name: "Files", Extensions: filters}}
	}
	return mygo.Dialog.Open(opts)
}
