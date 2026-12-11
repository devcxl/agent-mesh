package app

import (
	"os"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// TestMain pins the app suite to English so banner/notice assertions are
// deterministic regardless of the developer's LANG.
func TestMain(m *testing.M) {
	if err := i18n.SetLocale(i18n.En); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
