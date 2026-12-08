package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// LocalConfig configures LocalBackend for local filesystem object storage and signed HTTP upload/download.
type LocalConfig struct {
	RootDir       string
	BaseURL       string
	SigningSecret []byte
	Now           func() time.Time
}

// LocalBackend implements Backend and http.Handler for local filesystem storage with HMAC-signed URLs.
type LocalBackend struct {
	rootDir       string
	baseURL       string
	signingSecret []byte
	now           func() time.Time
	tempSeq       atomic.Uint64
}

var (
	_ Backend      = (*LocalBackend)(nil)
	_ NamedBackend = (*LocalBackend)(nil)
	_ http.Handler = (*LocalBackend)(nil)
)

// NewLocalBackend constructs a LocalBackend and ensures RootDir exists.
func NewLocalBackend(cfg LocalConfig) (*LocalBackend, error) {
	if strings.TrimSpace(cfg.RootDir) == "" {
		return nil, errors.New("storage/local: root_dir is required")
	}
	absRoot, err := filepath.Abs(filepath.Clean(cfg.RootDir))
	if err != nil {
		return nil, fmt.Errorf("storage/local: resolve root_dir: %w", err)
	}
	if err := os.MkdirAll(absRoot, 0o750); err != nil {
		return nil, fmt.Errorf("storage/local: create root_dir: %w", err)
	}

	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("storage/local: base_url is required")
	}
	parsedURL, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("storage/local: invalid base_url %q", cfg.BaseURL)
	}

	if len(cfg.SigningSecret) == 0 {
		return nil, errors.New("storage/local: signing_secret is required")
	}
	secretCopy := make([]byte, len(cfg.SigningSecret))
	copy(secretCopy, cfg.SigningSecret)

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &LocalBackend{
		rootDir:       absRoot,
		baseURL:       strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		signingSecret: secretCopy,
		now:           nowFn,
	}, nil
}

// BackendName reports the database storage_backend value ("local").
func (b *LocalBackend) BackendName() string {
	return "local"
}

// PresignPut creates an HMAC-signed local upload URL binding key, size, SHA-256, content-type, and expiry.
func (b *LocalBackend) PresignPut(
	_ context.Context,
	key string,
	contentLength int64,
	sha256Hex string,
	contentType string,
	ttl time.Duration,
) (PresignedRequest, error) {
	if _, err := b.resolvePath(key); err != nil {
		return PresignedRequest{}, err
	}
	if contentLength < 0 {
		return PresignedRequest{}, errors.New("storage/local: contentLength must be >= 0")
	}
	if ttl <= 0 {
		return PresignedRequest{}, errors.New("storage/local: ttl must be positive")
	}

	normSHA := ""
	if strings.TrimSpace(sha256Hex) != "" {
		var err error
		normSHA, err = normalizeSHA256Hex(sha256Hex)
		if err != nil {
			return PresignedRequest{}, err
		}
	}

	ct := strings.TrimSpace(contentType)
	now := b.now().UTC()
	expiresAt := now.Add(ttl)
	expUnix := expiresAt.Unix()
	sig := b.signPut(key, expUnix, contentLength, normSHA, ct)

	q := url.Values{}
	q.Set("op", "put")
	q.Set("key", key)
	q.Set("exp", strconv.FormatInt(expUnix, 10))
	q.Set("len", strconv.FormatInt(contentLength, 10))
	if normSHA != "" {
		q.Set("sha256", normSHA)
	}
	if ct != "" {
		q.Set("ct", ct)
	}
	q.Set("sig", sig)

	headers := map[string]string{
		"Content-Length": strconv.FormatInt(contentLength, 10),
	}
	if ct != "" {
		headers["Content-Type"] = ct
	}
	if normSHA != "" {
		headers["X-Content-SHA256"] = normSHA
	}

	return PresignedRequest{
		URL:       b.baseURL + "/objects?" + q.Encode(),
		Method:    http.MethodPut,
		Headers:   headers,
		ExpiresAt: expiresAt,
	}, nil
}

// PresignGet creates an HMAC-signed local download URL.
func (b *LocalBackend) PresignGet(
	_ context.Context,
	key string,
	filename string,
	ttl time.Duration,
) (PresignedRequest, error) {
	if _, err := b.resolvePath(key); err != nil {
		return PresignedRequest{}, err
	}
	if ttl <= 0 {
		return PresignedRequest{}, errors.New("storage/local: ttl must be positive")
	}

	cleanName := sanitizeDownloadFilename(filename)
	now := b.now().UTC()
	expiresAt := now.Add(ttl)
	expUnix := expiresAt.Unix()
	sig := b.signGet(key, expUnix, cleanName)

	q := url.Values{}
	q.Set("op", "get")
	q.Set("key", key)
	q.Set("exp", strconv.FormatInt(expUnix, 10))
	if cleanName != "" {
		q.Set("fn", cleanName)
	}
	q.Set("sig", sig)

	return PresignedRequest{
		URL:       b.baseURL + "/objects?" + q.Encode(),
		Method:    http.MethodGet,
		ExpiresAt: expiresAt,
	}, nil
}

// HeadObject inspects the stored file inside RootDir and computes its SHA-256 digest.
func (b *LocalBackend) HeadObject(_ context.Context, key string) (ObjectMeta, error) {
	if _, err := b.resolvePath(key); err != nil {
		return ObjectMeta{}, err
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("storage/local: open root: %w", err)
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ObjectMeta{}, ErrObjectNotFound
		}
		return ObjectMeta{}, fmt.Errorf("storage/local: open %q: %w", key, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("storage/local: stat %q: %w", key, err)
	}
	if info.IsDir() {
		return ObjectMeta{}, ErrObjectNotFound
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ObjectMeta{}, fmt.Errorf("storage/local: hash %q: %w", key, err)
	}
	shaHex := hex.EncodeToString(h.Sum(nil))

	return ObjectMeta{
		SizeBytes: info.Size(),
		SHA256Hex: shaHex,
		ETag:      shaHex,
	}, nil
}

// DeleteObject removes the stored file inside RootDir idempotently.
func (b *LocalBackend) DeleteObject(_ context.Context, key string) error {
	if _, err := b.resolvePath(key); err != nil {
		return err
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		return fmt.Errorf("storage/local: open root: %w", err)
	}
	defer func() { _ = root.Close() }()

	err = root.Remove(key)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("storage/local: remove %q: %w", key, err)
	}
	return nil
}

// ServeHTTP serves verified HMAC-signed PUT uploads and GET/HEAD downloads.
func (b *LocalBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	op := q.Get("op")
	key := q.Get("key")
	expStr := q.Get("exp")
	sigHex := q.Get("sig")

	if _, err := b.resolvePath(key); err != nil {
		http.Error(w, "invalid key", http.StatusBadRequest)
		return
	}
	expUnix, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid expiration", http.StatusBadRequest)
		return
	}
	if b.now().UTC().Unix() > expUnix {
		http.Error(w, "presigned url expired", http.StatusForbidden)
		return
	}

	switch op {
	case "put":
		if r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		b.handlePut(w, r, key, expUnix, q, sigHex)
	case "get":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		b.handleGet(w, r, key, expUnix, q, sigHex)
	default:
		http.Error(w, "invalid operation", http.StatusBadRequest)
	}
}

func (b *LocalBackend) handlePut(w http.ResponseWriter, r *http.Request, key string, expUnix int64, q url.Values, sigHex string) {
	expectedLen, err := strconv.ParseInt(q.Get("len"), 10, 64)
	if err != nil || expectedLen < 0 {
		http.Error(w, "invalid content length", http.StatusBadRequest)
		return
	}
	expectedSHA := strings.ToLower(q.Get("sha256"))
	expectedCT := q.Get("ct")

	expectedSig := b.signPut(key, expUnix, expectedLen, expectedSHA, expectedCT)
	if !verifyHexHMAC(sigHex, expectedSig) {
		http.Error(w, "invalid signature", http.StatusForbidden)
		return
	}

	if r.ContentLength >= 0 && r.ContentLength != expectedLen {
		http.Error(w, "content-length mismatch", http.StatusBadRequest)
		return
	}
	if expectedCT != "" {
		if gotCT := strings.TrimSpace(r.Header.Get("Content-Type")); gotCT != "" && gotCT != expectedCT {
			http.Error(w, "content-type mismatch", http.StatusBadRequest)
			return
		}
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		http.Error(w, "storage unavailable", http.StatusInternalServerError)
		return
	}
	defer func() { _ = root.Close() }()

	parentDir := path.Dir(key)
	if parentDir != "." && parentDir != "" {
		if err := root.MkdirAll(parentDir, 0o750); err != nil {
			http.Error(w, "failed to prepare storage directory", http.StatusInternalServerError)
			return
		}
	}

	seq := b.tempSeq.Add(1)
	tmpKey := fmt.Sprintf("%s.tmp.%d.%d", key, b.now().UnixNano(), seq)
	tmpFile, err := root.OpenFile(tmpKey, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		http.Error(w, "failed to allocate staging file", http.StatusInternalServerError)
		return
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = tmpFile.Close()
			_ = root.Remove(tmpKey)
		}
	}()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), io.LimitReader(r.Body, expectedLen+1))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if written != expectedLen {
		http.Error(w, "uploaded byte count mismatch", http.StatusBadRequest)
		return
	}

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if expectedSHA != "" && !strings.EqualFold(actualSHA, expectedSHA) {
		http.Error(w, "uploaded sha256 mismatch", http.StatusBadRequest)
		return
	}

	if err := tmpFile.Close(); err != nil {
		http.Error(w, "failed to flush uploaded file", http.StatusInternalServerError)
		return
	}
	if err := root.Rename(tmpKey, key); err != nil {
		http.Error(w, "failed to commit uploaded file", http.StatusInternalServerError)
		return
	}
	cleanupTmp = false

	w.Header().Set("ETag", `"`+actualSHA+`"`)
	w.WriteHeader(http.StatusOK)
}

func (b *LocalBackend) handleGet(w http.ResponseWriter, r *http.Request, key string, expUnix int64, q url.Values, sigHex string) {
	fn := q.Get("fn")
	expectedSig := b.signGet(key, expUnix, fn)
	if !verifyHexHMAC(sigHex, expectedSig) {
		http.Error(w, "invalid signature", http.StatusForbidden)
		return
	}

	root, err := os.OpenRoot(b.rootDir)
	if err != nil {
		http.Error(w, "storage unavailable", http.StatusInternalServerError)
		return
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to open object", http.StatusForbidden)
		return
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	if cleanName := sanitizeDownloadFilename(fn); cleanName != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
			"filename": cleanName,
		}))
	}

	http.ServeContent(w, r, path.Base(key), info.ModTime(), f)
}

func (b *LocalBackend) resolvePath(key string) (string, error) {
	if err := validateObjectKey(key); err != nil {
		return "", err
	}
	joined := filepath.Join(b.rootDir, filepath.FromSlash(key))
	cleaned := filepath.Clean(joined)
	rel, err := filepath.Rel(b.rootDir, cleaned)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("storage/local: path escapes root directory")
	}
	return cleaned, nil
}

func (b *LocalBackend) signPut(key string, expUnix int64, contentLength int64, sha256Hex string, contentType string) string {
	payload := fmt.Sprintf("PUT\n%s\n%d\n%d\n%s\n%s",
		key, expUnix, contentLength, strings.ToLower(sha256Hex), contentType)
	return hex.EncodeToString(hmacSHA256(b.signingSecret, payload))
}

func (b *LocalBackend) signGet(key string, expUnix int64, filename string) string {
	payload := fmt.Sprintf("GET\n%s\n%d\n%s", key, expUnix, filename)
	return hex.EncodeToString(hmacSHA256(b.signingSecret, payload))
}

func verifyHexHMAC(providedHex, expectedHex string) bool {
	provided, err1 := hex.DecodeString(strings.TrimSpace(providedHex))
	expected, err2 := hex.DecodeString(expectedHex)
	if err1 != nil || err2 != nil || len(provided) != len(expected) {
		return false
	}
	return hmac.Equal(provided, expected)
}
