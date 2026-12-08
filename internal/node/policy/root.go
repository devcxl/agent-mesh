package policy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrPathEscape is returned when a path attempts to leave the confined worktree root
	// via "..", absolute path outside root, or a symlink pointing outside root.
	ErrPathEscape = errors.New("path escapes confined worktree root")
)

// RootConfiner confines all filesystem operations strictly within a worktree root using os.Root.
type RootConfiner struct {
	rootDir string
	root    *os.Root
}

// OpenRoot opens an os.Root confined to worktreeDir.
func OpenRoot(worktreeDir string) (*RootConfiner, error) {
	if strings.TrimSpace(worktreeDir) == "" {
		return nil, errors.New("worktree directory must not be empty")
	}
	absDir, err := filepath.Abs(worktreeDir)
	if err != nil {
		return nil, fmt.Errorf("resolve absolute worktree dir: %w", err)
	}
	resolvedDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, fmt.Errorf("eval symlinks for worktree dir: %w", err)
	}
	root, err := os.OpenRoot(resolvedDir)
	if err != nil {
		return nil, fmt.Errorf("open os.Root: %w", err)
	}
	return &RootConfiner{
		rootDir: resolvedDir,
		root:    root,
	}, nil
}

// Close releases the underlying os.Root handle.
func (r *RootConfiner) Close() error {
	if r == nil || r.root == nil {
		return nil
	}
	return r.root.Close()
}

// RootDir returns the canonical absolute root directory path.
func (r *RootConfiner) RootDir() string {
	if r == nil {
		return ""
	}
	return r.rootDir
}

// RelPath normalizes an input path (relative or inside-root absolute) into a local relative path.
// It rejects NUL bytes, ".." escapes, and absolute paths outside RootDir.
func (r *RootConfiner) RelPath(input string) (string, error) {
	if r == nil || r.root == nil {
		return "", errors.New("root confiner is not initialized")
	}
	if strings.ContainsRune(input, '\x00') {
		return "", fmt.Errorf("%w: NUL byte in path", ErrPathEscape)
	}
	trimmed := strings.TrimSpace(input)
	if trimmed == "" || trimmed == "." {
		return ".", nil
	}

	var rel string
	if filepath.IsAbs(trimmed) {
		absTarget := filepath.Clean(trimmed)
		var err error
		rel, err = filepath.Rel(r.rootDir, absTarget)
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrPathEscape, err)
		}
	} else {
		rel = filepath.Clean(trimmed)
	}

	if rel == "." {
		return ".", nil
	}
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %q", ErrPathEscape, input)
	}
	return filepath.ToSlash(rel), nil
}

// CheckReadPath verifies that path resolves within RootDir and does not escape via symlinks.
func (r *RootConfiner) CheckReadPath(path string) (string, error) {
	rel, err := r.RelPath(path)
	if err != nil {
		return "", err
	}
	if _, err := r.root.Stat(rel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return rel, err
		}
		return "", fmt.Errorf("%w: %v", ErrPathEscape, err)
	}
	return rel, nil
}

// CheckWritePath verifies that a path (and any existing ancestor directories) stays strictly
// inside RootDir without symlink escapes, even if the leaf file does not exist yet.
func (r *RootConfiner) CheckWritePath(path string) (string, error) {
	rel, err := r.RelPath(path)
	if err != nil {
		return "", err
	}
	if rel == "." {
		return "", fmt.Errorf("%w: cannot target root directory as file", ErrPathEscape)
	}

	// Check every existing path prefix from root down to the leaf via os.Root.
	parts := strings.Split(rel, "/")
	cur := ""
	for i, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		_, statErr := r.root.Stat(cur)
		if statErr == nil {
			continue
		}
		if errors.Is(statErr, fs.ErrNotExist) {
			// Ensure an existing dangling symlink at this exact component doesn't point outside root.
			if _, lstatErr := r.root.Lstat(cur); lstatErr == nil {
				return "", fmt.Errorf("%w: symlink at %q cannot be traversed", ErrPathEscape, cur)
			}
			// Remaining segments don't exist yet; safe to create if under os.Root.
			_ = i
			break
		}
		return "", fmt.Errorf("%w: %v", ErrPathEscape, statErr)
	}
	return rel, nil
}

// ReadFile reads a file strictly confined inside the root.
func (r *RootConfiner) ReadFile(path string) ([]byte, error) {
	rel, err := r.RelPath(path)
	if err != nil {
		return nil, err
	}
	data, err := r.root.ReadFile(rel)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && isEscapeError(err) {
			return nil, fmt.Errorf("%w: %v", ErrPathEscape, err)
		}
		return nil, err
	}
	return data, nil
}

// WriteFile writes data to a file strictly confined inside the root, creating parent
// directories inside os.Root if needed.
func (r *RootConfiner) WriteFile(path string, data []byte, perm os.FileMode) error {
	rel, err := r.CheckWritePath(path)
	if err != nil {
		return err
	}
	parent := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if parent != "." && parent != "" {
		if err := r.root.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("mkdir confined parent: %w", err)
		}
	}
	if err := r.root.WriteFile(rel, data, perm); err != nil {
		if isEscapeError(err) {
			return fmt.Errorf("%w: %v", ErrPathEscape, err)
		}
		return err
	}
	return nil
}

// Open opens a file strictly confined inside the root.
func (r *RootConfiner) Open(path string) (*os.File, error) {
	rel, err := r.RelPath(path)
	if err != nil {
		return nil, err
	}
	f, err := r.root.Open(rel)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && isEscapeError(err) {
			return nil, fmt.Errorf("%w: %v", ErrPathEscape, err)
		}
		return nil, err
	}
	return f, nil
}

// Stat stats a path strictly confined inside the root.
func (r *RootConfiner) Stat(path string) (fs.FileInfo, error) {
	rel, err := r.RelPath(path)
	if err != nil {
		return nil, err
	}
	info, err := r.root.Stat(rel)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && isEscapeError(err) {
			return nil, fmt.Errorf("%w: %v", ErrPathEscape, err)
		}
		return nil, err
	}
	return info, nil
}

// Lstat lstats a path strictly confined inside the root without following the final symlink.
func (r *RootConfiner) Lstat(path string) (fs.FileInfo, error) {
	rel, err := r.RelPath(path)
	if err != nil {
		return nil, err
	}
	return r.root.Lstat(rel)
}

// FS returns an fs.FS confined to the root.
func (r *RootConfiner) FS() fs.FS {
	if r == nil || r.root == nil {
		return nil
	}
	return r.root.FS()
}

func isEscapeError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "escapes from parent") ||
		strings.Contains(msg, "path escapes") ||
		strings.Contains(msg, "not permitted")
}
