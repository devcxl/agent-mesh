package real_e2e

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func randomHex(t *testing.T, size int) string {
	t.Helper()
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("generate random bytes: %v", err)
	}
	return hex.EncodeToString(buf)
}

// newWGPublicKey returns a valid, non-zero base64 X25519 public key. WireGuard
// is not enabled in this suite, but JoinMesh still validates the enrollment key.
func newWGPublicKey(t *testing.T) string {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate X25519 key: %v", err)
	}
	return base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())
}

func newGitRepo(t *testing.T, parent, name string) (string, string) {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create repo dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Real E2E fixture\n"), 0o644); err != nil {
		t.Fatalf("write repo fixture: %v", err)
	}
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "-c", "user.name=Real E2E", "-c", "user.email=real-e2e@example.invalid", "commit", "-q", "-m", "initial")
	return dir, strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = cleanEnv(map[string]string{})
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func assertRepoUnchanged(t *testing.T, dir, wantHead string) {
	t.Helper()
	gotHead := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
	if gotHead != wantHead {
		t.Fatalf("worktree HEAD changed: got %s want %s", gotHead, wantHead)
	}
	status := strings.TrimSpace(runGit(t, dir, "status", "--porcelain"))
	if status != "" {
		t.Fatalf("worktree was modified by the turn:\n%s", status)
	}
}
