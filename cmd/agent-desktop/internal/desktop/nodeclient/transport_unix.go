//go:build linux || darwin

package nodeclient

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

func newTransport(socketPath string) *http.Transport {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}
}

func checkTokenMode(mode os.FileMode) error {
	if mode.Perm()&0o077 != 0 {
		return fmt.Errorf("token file mode %04o is too open; expected 0600", mode.Perm())
	}
	return nil
}
