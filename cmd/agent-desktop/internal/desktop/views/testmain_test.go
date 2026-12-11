package views

import (
	"os"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// TestMain pins the views suite to English so label assertions and accessible
// names are deterministic regardless of the developer's LANG. Tests that
// exercise locale switching restore English themselves.
func TestMain(m *testing.M) {
	if err := i18n.SetLocale(i18n.En); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
