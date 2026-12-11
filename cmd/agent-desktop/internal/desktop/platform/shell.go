package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"
)

// RegisterScheme registers agentmesh:// so the OS launches or focuses the app
// for deep links. Call it before Run.
func RegisterScheme() error {
	if err := mygo.App.RegisterURLScheme(Scheme); err != nil {
		return fmt.Errorf("desktop platform: register %s://: %w", Scheme, err)
	}
	return nil
}

// OnOpenURL registers the deep-link callback for URLs the OS delivers to this
// process.
func OnOpenURL(fn func(url string)) func() {
	return mygo.App.OnOpenURL(fn)
}

// RequestSingleInstanceLock asks the OS for the single-instance lock. It
// returns false when another instance owns it and the command line was already
// forwarded to that instance; the caller should exit quietly.
func RequestSingleInstanceLock() bool {
	return mygo.App.RequestSingleInstanceLock()
}

// OnSecondInstance receives the command line of a later launch in the first
// instance.
func OnSecondInstance(fn func(args []string, workingDir string)) func() {
	return mygo.App.OnSecondInstance(fn)
}

// ExtractDeepLinks returns the agentmesh:// URLs in command line arguments.
// The second-instance callback and Linux/Windows launches hand URLs as
// arguments rather than through a platform event.
func ExtractDeepLinks(args []string) []string {
	prefix := Scheme + "://"
	var urls []string
	for _, arg := range args {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(arg)), prefix) {
			urls = append(urls, arg)
		}
	}
	return urls
}

// DataDir returns the per-user directory for desktop state (device id, cache,
// token fallback). It is created with 0700 permissions.
func DataDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		return "", fmt.Errorf("desktop platform: user config dir: %w", err)
	}
	dir := filepath.Join(base, "agent-mesh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("desktop platform: create data dir: %w", err)
	}
	return dir, nil
}
