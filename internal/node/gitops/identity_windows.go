//go:build windows

package gitops

// statIdentity is best-effort on Windows: the canonical root/git-dir path match
// and symlink rejection still bind the checkout identity.
func statIdentity(path string) (dev, ino uint64) {
	return 0, 0
}
