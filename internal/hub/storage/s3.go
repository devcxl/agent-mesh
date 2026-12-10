package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	emptyPayloadSHA256Hex = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxPresignTTL         = 7 * 24 * time.Hour
)

// S3Config configures S3Backend for AWS S3, Cloudflare R2, or MinIO.
type S3Config struct {
	Endpoint        string
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	ForcePathStyle  bool
	BackendType     string // "s3" (default), "r2", or "minio"
	HTTPClient      *http.Client
	Now             func() time.Time
}

// S3Backend implements Backend using pure Go stdlib AWS SigV4 signing.
type S3Backend struct {
	endpoint        *url.URL
	region          string
	bucket          string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	forcePathStyle  bool
	backendType     string
	httpClient      *http.Client
	now             func() time.Time
}

var (
	_ Backend      = (*S3Backend)(nil)
	_ NamedBackend = (*S3Backend)(nil)
)

// NewS3Backend constructs an S3Backend from cfg.
func NewS3Backend(cfg S3Config) (*S3Backend, error) {
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return nil, errors.New("storage/s3: endpoint is required")
	}
	parsed, err := url.Parse(strings.TrimSpace(cfg.Endpoint))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("storage/s3: invalid endpoint %q", cfg.Endpoint)
	}
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		return nil, errors.New("storage/s3: bucket is required")
	}
	if strings.TrimSpace(cfg.AccessKeyID) == "" || cfg.SecretAccessKey == "" {
		return nil, errors.New("storage/s3: access key and secret key are required")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	backendType := strings.ToLower(strings.TrimSpace(cfg.BackendType))
	if backendType == "" {
		backendType = "s3"
	}
	switch backendType {
	case "s3", "r2", "minio":
	default:
		return nil, fmt.Errorf("storage/s3: unsupported backend type %q", backendType)
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &S3Backend{
		endpoint:        parsed,
		region:          region,
		bucket:          bucket,
		accessKeyID:     cfg.AccessKeyID,
		secretAccessKey: cfg.SecretAccessKey,
		sessionToken:    cfg.SessionToken,
		forcePathStyle:  cfg.ForcePathStyle,
		backendType:     backendType,
		httpClient:      client,
		now:             nowFn,
	}, nil
}

// BackendName reports the database storage_backend value ("s3", "r2", or "minio").
func (b *S3Backend) BackendName() string {
	return b.backendType
}

// PresignPut generates a SigV4 presigned PUT URL binding content-length and x-amz-checksum-sha256.
func (b *S3Backend) PresignPut(
	_ context.Context,
	key string,
	contentLength int64,
	sha256Hex string,
	contentType string,
	ttl time.Duration,
) (PresignedRequest, error) {
	if err := validateObjectKey(key); err != nil {
		return PresignedRequest{}, err
	}
	if contentLength < 0 {
		return PresignedRequest{}, errors.New("storage/s3: contentLength must be >= 0")
	}
	if ttl < time.Second || ttl > maxPresignTTL {
		return PresignedRequest{}, fmt.Errorf("storage/s3: ttl must be between 1s and %s", maxPresignTTL)
	}

	var checksumB64 string
	if strings.TrimSpace(sha256Hex) != "" {
		normalized, err := normalizeSHA256Hex(sha256Hex)
		if err != nil {
			return PresignedRequest{}, err
		}
		rawDigest, _ := hex.DecodeString(normalized)
		checksumB64 = base64.StdEncoding.EncodeToString(rawDigest)
	}

	host, canonicalURI := b.objectTarget(key)
	signedMap := map[string]string{
		"host":           host,
		"content-length": strconv.FormatInt(contentLength, 10),
	}
	outHeaders := map[string]string{
		"Content-Length": strconv.FormatInt(contentLength, 10),
	}
	if ct := strings.TrimSpace(contentType); ct != "" {
		signedMap["content-type"] = ct
		outHeaders["Content-Type"] = ct
	}
	if checksumB64 != "" {
		signedMap["x-amz-checksum-sha256"] = checksumB64
		outHeaders["x-amz-checksum-sha256"] = checksumB64
	}

	now := b.now().UTC()
	signedURL := b.presignURL(http.MethodPut, host, canonicalURI, nil, signedMap, now, ttl)
	return PresignedRequest{
		URL:       signedURL,
		Method:    http.MethodPut,
		Headers:   outHeaders,
		ExpiresAt: now.Add(ttl),
	}, nil
}

// PresignGet generates a SigV4 presigned GET URL with optional content-disposition filename.
func (b *S3Backend) PresignGet(
	_ context.Context,
	key string,
	filename string,
	ttl time.Duration,
) (PresignedRequest, error) {
	if err := validateObjectKey(key); err != nil {
		return PresignedRequest{}, err
	}
	if ttl < time.Second || ttl > maxPresignTTL {
		return PresignedRequest{}, fmt.Errorf("storage/s3: ttl must be between 1s and %s", maxPresignTTL)
	}

	host, canonicalURI := b.objectTarget(key)
	extraQuery := map[string]string{}
	if cleanName := sanitizeDownloadFilename(filename); cleanName != "" {
		extraQuery["response-content-disposition"] = mime.FormatMediaType("attachment", map[string]string{
			"filename": cleanName,
		})
	}

	now := b.now().UTC()
	signedURL := b.presignURL(http.MethodGet, host, canonicalURI, extraQuery, map[string]string{
		"host": host,
	}, now, ttl)
	return PresignedRequest{
		URL:       signedURL,
		Method:    http.MethodGet,
		ExpiresAt: now.Add(ttl),
	}, nil
}

// HeadObject performs a SigV4-authenticated HEAD request and extracts size and SHA-256 checksum.
func (b *S3Backend) HeadObject(ctx context.Context, key string) (ObjectMeta, error) {
	if err := validateObjectKey(key); err != nil {
		return ObjectMeta{}, err
	}

	req, err := b.newSignedRequest(ctx, http.MethodHead, key, map[string]string{
		"x-amz-checksum-mode": "ENABLED",
	})
	if err != nil {
		return ObjectMeta{}, err
	}

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("storage/s3: head object: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusNotFound {
		return ObjectMeta{}, ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ObjectMeta{}, fmt.Errorf("storage/s3: head object returned status %d", resp.StatusCode)
	}

	sizeBytes := resp.ContentLength
	if sizeBytes < 0 {
		if cl := strings.TrimSpace(resp.Header.Get("Content-Length")); cl != "" {
			parsed, err := strconv.ParseInt(cl, 10, 64)
			if err != nil {
				return ObjectMeta{}, fmt.Errorf("storage/s3: invalid Content-Length %q: %w", cl, err)
			}
			sizeBytes = parsed
		}
	}

	var shaHex string
	if csum := strings.TrimSpace(resp.Header.Get("x-amz-checksum-sha256")); csum != "" {
		raw, err := base64.StdEncoding.DecodeString(csum)
		if err != nil || len(raw) != 32 {
			return ObjectMeta{}, fmt.Errorf("storage/s3: invalid x-amz-checksum-sha256 header")
		}
		shaHex = hex.EncodeToString(raw)
	} else if metaSha := strings.TrimSpace(resp.Header.Get("x-amz-meta-sha256")); metaSha != "" {
		norm, err := normalizeSHA256Hex(metaSha)
		if err == nil {
			shaHex = norm
		}
	}

	return ObjectMeta{
		SizeBytes:   sizeBytes,
		SHA256Hex:   shaHex,
		ContentType: resp.Header.Get("Content-Type"),
		ETag:        strings.Trim(resp.Header.Get("ETag"), `"`),
	}, nil
}

// HashObject streams the object once and computes SHA-256 locally. It is the
// fallback for S3-compatible providers that do not return a checksum header,
// ensuring ConfirmUpload never skips integrity verification.
func (b *S3Backend) HashObject(ctx context.Context, key string) (ObjectMeta, error) {
	if err := validateObjectKey(key); err != nil {
		return ObjectMeta{}, err
	}
	req, err := b.newSignedRequest(ctx, http.MethodGet, key, nil)
	if err != nil {
		return ObjectMeta{}, err
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("storage/s3: get object: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return ObjectMeta{}, ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return ObjectMeta{}, fmt.Errorf("storage/s3: get object returned status %d", resp.StatusCode)
	}

	h := sha256.New()
	written, err := io.Copy(h, resp.Body)
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("storage/s3: hash object: %w", err)
	}
	shaHex := hex.EncodeToString(h.Sum(nil))
	return ObjectMeta{
		SizeBytes:   written,
		SHA256Hex:   shaHex,
		ContentType: resp.Header.Get("Content-Type"),
		ETag:        strings.Trim(resp.Header.Get("ETag"), `"`),
	}, nil
}

// DeleteObject performs a SigV4-authenticated DELETE request. Missing objects succeed idempotently.
func (b *S3Backend) DeleteObject(ctx context.Context, key string) error {
	if err := validateObjectKey(key); err != nil {
		return err
	}

	req, err := b.newSignedRequest(ctx, http.MethodDelete, key, nil)
	if err != nil {
		return err
	}

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("storage/s3: delete object: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("storage/s3: delete object returned status %d", resp.StatusCode)
	}
}

func (b *S3Backend) objectTarget(key string) (host string, canonicalURI string) {
	basePath := strings.TrimRight(b.endpoint.Path, "/")
	encodedKey := awsURIEncode(strings.TrimLeft(key, "/"), false)
	if b.forcePathStyle {
		host = b.endpoint.Host
		canonicalURI = basePath + "/" + awsURIEncode(b.bucket, true) + "/" + encodedKey
	} else {
		host = b.bucket + "." + b.endpoint.Host
		canonicalURI = basePath + "/" + encodedKey
	}
	if !strings.HasPrefix(canonicalURI, "/") {
		canonicalURI = "/" + canonicalURI
	}
	return host, canonicalURI
}

func (b *S3Backend) presignURL(
	method string,
	host string,
	canonicalURI string,
	extraQuery map[string]string,
	signedHeaders map[string]string,
	now time.Time,
	ttl time.Duration,
) string {
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, b.region)

	canonicalHeaders, signedHeaderList := buildCanonicalHeaders(signedHeaders)

	query := make(map[string]string, len(extraQuery)+6)
	for k, v := range extraQuery {
		query[k] = v
	}
	query["X-Amz-Algorithm"] = "AWS4-HMAC-SHA256"
	query["X-Amz-Credential"] = b.accessKeyID + "/" + credentialScope
	query["X-Amz-Date"] = amzDate
	query["X-Amz-Expires"] = strconv.FormatInt(int64(ttl.Seconds()), 10)
	query["X-Amz-SignedHeaders"] = signedHeaderList
	if b.sessionToken != "" {
		query["X-Amz-Security-Token"] = b.sessionToken
	}

	canonicalQuery := buildCanonicalQuery(query)
	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaderList,
		"UNSIGNED-PAYLOAD",
	}, "\n")

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256HexString(canonicalRequest),
	}, "\n")

	sig := signSigV4(b.secretAccessKey, dateStamp, b.region, "s3", stringToSign)
	return fmt.Sprintf("%s://%s%s?%s&X-Amz-Signature=%s",
		b.endpoint.Scheme, host, canonicalURI, canonicalQuery, sig)
}

func (b *S3Backend) newSignedRequest(
	ctx context.Context,
	method string,
	key string,
	extraHeaders map[string]string,
) (*http.Request, error) {
	host, canonicalURI := b.objectTarget(key)
	targetURL := fmt.Sprintf("%s://%s%s", b.endpoint.Scheme, host, canonicalURI)

	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Host = host

	now := b.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, b.region)

	headersToSign := map[string]string{
		"host":                 host,
		"x-amz-content-sha256": emptyPayloadSHA256Hex,
		"x-amz-date":           amzDate,
	}
	req.Header.Set("X-Amz-Content-Sha256", emptyPayloadSHA256Hex)
	req.Header.Set("X-Amz-Date", amzDate)

	if b.sessionToken != "" {
		headersToSign["x-amz-security-token"] = b.sessionToken
		req.Header.Set("X-Amz-Security-Token", b.sessionToken)
	}
	for k, v := range extraHeaders {
		lk := strings.ToLower(strings.TrimSpace(k))
		headersToSign[lk] = strings.TrimSpace(v)
		req.Header.Set(k, v)
	}

	canonicalHeaders, signedHeaderList := buildCanonicalHeaders(headersToSign)
	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		"",
		canonicalHeaders,
		signedHeaderList,
		emptyPayloadSHA256Hex,
	}, "\n")

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256HexString(canonicalRequest),
	}, "\n")

	sig := signSigV4(b.secretAccessKey, dateStamp, b.region, "s3", stringToSign)
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		b.accessKeyID, credentialScope, signedHeaderList, sig,
	))

	return req, nil
}

func buildCanonicalHeaders(headers map[string]string) (string, string) {
	keys := make([]string, 0, len(headers))
	norm := make(map[string]string, len(headers))
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		keys = append(keys, lk)
		norm[lk] = strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
	}
	sort.Strings(keys)

	var hdrBuilder strings.Builder
	for _, k := range keys {
		hdrBuilder.WriteString(k)
		hdrBuilder.WriteByte(':')
		hdrBuilder.WriteString(norm[k])
		hdrBuilder.WriteByte('\n')
	}
	return hdrBuilder.String(), strings.Join(keys, ";")
}

func buildCanonicalQuery(params map[string]string) string {
	type kv struct {
		ek string
		ev string
	}
	pairs := make([]kv, 0, len(params))
	for k, v := range params {
		pairs = append(pairs, kv{
			ek: awsURIEncode(k, true),
			ev: awsURIEncode(v, true),
		})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].ek != pairs[j].ek {
			return pairs[i].ek < pairs[j].ek
		}
		return pairs[i].ev < pairs[j].ev
	})

	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.ek + "=" + p.ev
	}
	return strings.Join(parts, "&")
}

func awsURIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	const hexDigits = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		isUnreserved := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~'
		if isUnreserved || (!encodeSlash && c == '/') {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func signSigV4(secretKey, dateStamp, region, service, stringToSign string) string {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	return hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
}

func validateObjectKey(key string) error {
	if key == "" || strings.ContainsRune(key, '\x00') || strings.ContainsRune(key, '\\') {
		return errors.New("storage: invalid object key")
	}
	if strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return errors.New("storage: object key must not start or end with '/'")
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("storage: object key contains invalid path segment")
		}
		for i := 0; i < len(seg); i++ {
			if seg[i] < 0x20 || seg[i] == 0x7f {
				return errors.New("storage: object key contains control character")
			}
		}
	}
	return nil
}

func sanitizeDownloadFilename(name string) string {
	clean := strings.TrimSpace(name)
	if clean == "" {
		return ""
	}
	clean = path.Base(strings.ReplaceAll(clean, "\\", "/"))
	clean = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' {
			return -1
		}
		return r
	}, clean)
	if clean == "" || clean == "." || clean == ".." {
		return ""
	}
	return clean
}
