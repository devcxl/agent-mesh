package notification

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	webPushRecordSize = 4096
	webPushSaltSize   = 16
	webPushCEKSize    = 16
	webPushNonceSize  = 12
)

type webPushConfig struct {
	Endpoint       string `json:"endpoint"`
	Subject        string `json:"subject"`
	VAPIDPublicKey string `json:"vapid_public_key"`
	TTL            int    `json:"ttl,omitempty"`
	Keys           struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

type vapidSecretJSON struct {
	PrivateKey string `json:"vapid_private_key"`
	PublicKey  string `json:"vapid_public_key,omitempty"`
}

// VAPIDKeyPair is a Hub-managed P-256 VAPID signing key. The private key never
// leaves the Hub; clients only receive Public.
type VAPIDKeyPair struct {
	Private *ecdsa.PrivateKey
	Public  string // base64url (unpadded) uncompressed P-256 point
}

// PublicKey returns the base64url public key served to browsers.
func (k *VAPIDKeyPair) PublicKey() string {
	if k == nil {
		return ""
	}
	return k.Public
}

// ParseVAPIDKeyPair validates a configured private key (base64/hex/PEM or the
// JSON {"vapid_private_key":...} form) and an optional public key. The public
// key is re-derived and must match when one is supplied.
func ParseVAPIDKeyPair(publicKey, privateKey string) (*VAPIDKeyPair, error) {
	if strings.TrimSpace(privateKey) == "" {
		return nil, errors.New("vapid private key is required")
	}
	priv, _, err := parseVAPIDKeys([]byte(privateKey), "")
	if err != nil {
		return nil, err
	}
	derived := encodeUncompressedP256(&priv.PublicKey)
	if provided := strings.TrimSpace(publicKey); provided != "" {
		decoded, err := decodeBase64Flexible(provided)
		if err != nil {
			return nil, fmt.Errorf("decode vapid public key: %w", err)
		}
		if len(decoded) != 65 || decoded[0] != 0x04 {
			return nil, errors.New("vapid public key must be an uncompressed P-256 point")
		}
		if !bytes.Equal(decoded, derived) {
			return nil, errors.New("vapid public key does not match the private key")
		}
	}
	return &VAPIDKeyPair{
		Private: priv,
		Public:  base64.RawURLEncoding.EncodeToString(derived),
	}, nil
}

// GenerateVAPIDKeyPair creates an ephemeral P-256 pair for explicit dev mode.
func GenerateVAPIDKeyPair() (*VAPIDKeyPair, error) {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	priv, _, err := buildVAPIDKey(key.Bytes(), "", "")
	if err != nil {
		return nil, err
	}
	return &VAPIDKeyPair{
		Private: priv,
		Public:  base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
	}, nil
}

// WebPushSender delivers Web Push notifications using VAPID JWT (RFC 8292) and aes128gcm payload encryption (RFC 8291).
type WebPushSender struct {
	HTTPClient *http.Client
	Now        func() time.Time
	// HubVAPID is used when a channel has no per-channel VAPID secret, so
	// clients never need to supply the private key.
	HubVAPID *VAPIDKeyPair
}

// NewWebPushSender creates a WebPushSender.
func NewWebPushSender(client *http.Client, now func() time.Time, hubVAPID *VAPIDKeyPair) *WebPushSender {
	if client == nil {
		client = NewSafeHTTPClient(defaultHTTPTimeout)
	}
	if now == nil {
		now = time.Now
	}
	return &WebPushSender{HTTPClient: client, Now: now, HubVAPID: hubVAPID}
}

// Send encrypts the sanitized NotificationPayload (when subscription keys are present) and POSTs with VAPID authorization.
func (s *WebPushSender) Send(ctx context.Context, ch ChannelRecord, secret []byte, payload NotificationPayload) error {
	var cfg webPushConfig
	if len(ch.ConfigJSON) > 0 {
		if err := json.Unmarshal(ch.ConfigJSON, &cfg); err != nil {
			return fmt.Errorf("webpush: decode config: %w", err)
		}
	}
	endpointURL, err := validateHTTPURL(cfg.Endpoint)
	if err != nil {
		return fmt.Errorf("webpush: %w", err)
	}

	privKey, pubKeyB64, err := s.resolveVAPIDKeys(secret, cfg.VAPIDPublicKey)
	if err != nil {
		return fmt.Errorf("webpush: %w", err)
	}

	subject := strings.TrimSpace(cfg.Subject)
	if subject == "" {
		subject = "mailto:notifications@agent-mesh.local"
	}
	audience := fmt.Sprintf("%s://%s", endpointURL.Scheme, endpointURL.Host)
	exp := s.Now().UTC().Add(12 * time.Hour).Unix()

	jwtToken, err := BuildVAPIDJWT(privKey, audience, subject, exp)
	if err != nil {
		return fmt.Errorf("webpush: build VAPID JWT: %w", err)
	}

	plainBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("webpush: marshal payload: %w", err)
	}

	var bodyBytes []byte
	contentEncoding := ""
	contentType := "application/octet-stream"

	p256dh := strings.TrimSpace(cfg.Keys.P256DH)
	authB64 := strings.TrimSpace(cfg.Keys.Auth)
	if p256dh != "" || authB64 != "" {
		if p256dh == "" || authB64 == "" {
			return errors.New("webpush: both keys.p256dh and keys.auth must be provided for encrypted push")
		}
		uaPub, err := decodeBase64Flexible(p256dh)
		if err != nil {
			return fmt.Errorf("webpush: decode p256dh: %w", err)
		}
		authSecret, err := decodeBase64Flexible(authB64)
		if err != nil {
			return fmt.Errorf("webpush: decode auth: %w", err)
		}
		bodyBytes, err = EncryptWebPushPayload(plainBytes, uaPub, authSecret)
		if err != nil {
			return fmt.Errorf("webpush: encrypt payload: %w", err)
		}
		contentEncoding = "aes128gcm"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", fmt.Sprintf("vapid t=%s, k=%s", jwtToken, pubKeyB64))
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = 300
	}
	req.Header.Set("TTL", fmt.Sprintf("%d", ttl))
	req.Header.Set("Urgency", "high")
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webpush: http %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return nil
}

// resolveVAPIDKeys prefers a per-channel secret, then the Hub-managed key.
func (s *WebPushSender) resolveVAPIDKeys(secret []byte, cfgPubKey string) (*ecdsa.PrivateKey, string, error) {
	if len(secret) > 0 {
		return parseVAPIDKeys(secret, cfgPubKey)
	}
	if s.HubVAPID == nil || s.HubVAPID.Private == nil {
		return nil, "", errors.New("web push has no VAPID key: configure the Hub key or a channel secret")
	}
	// The browser subscribed with the Hub public key, so ignore any stale
	// channel-level key that would not match this private key.
	return s.HubVAPID.Private, s.HubVAPID.Public, nil
}

// BuildVAPIDJWT constructs and signs an ES256 VAPID JWT per RFC 8292.
func BuildVAPIDJWT(priv *ecdsa.PrivateKey, audience, subject string, expUnix int64) (string, error) {
	if priv == nil {
		return "", errors.New("nil ECDSA private key")
	}
	if _, err := url.Parse(audience); err != nil || audience == "" {
		return "", errors.New("invalid VAPID audience")
	}
	headerJSON, _ := json.Marshal(map[string]string{
		"typ": "JWT",
		"alg": "ES256",
	})
	claimsJSON, _ := json.Marshal(map[string]any{
		"aud": audience,
		"exp": expUnix,
		"sub": subject,
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))

	r, sVal, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	sVal.FillBytes(sig[32:])

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// EncryptWebPushPayload encrypts plaintext per RFC 8291 (aes128gcm content encoding) using crypto/ecdh + AES-128-GCM.
func EncryptWebPushPayload(plaintext, uaPublicBytes, authSecret []byte) ([]byte, error) {
	uaPubKey, err := ecdh.P256().NewPublicKey(uaPublicBytes)
	if err != nil {
		return nil, fmt.Errorf("invalid subscriber p256dh key: %w", err)
	}
	if len(authSecret) != 16 {
		return nil, fmt.Errorf("auth secret must be 16 bytes, got %d", len(authSecret))
	}

	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	asPubBytes := asPriv.PublicKey().Bytes()

	sharedSecret, err := asPriv.ECDH(uaPubKey)
	if err != nil {
		return nil, err
	}

	// RFC 8291 Section 3.3:
	// PRK_key = HMAC-SHA-256(auth_secret, ecdh_secret)
	// key_info = "WebPush: info\0" || ua_public || as_public
	// IKM = HMAC-SHA-256(PRK_key, key_info || 0x01)
	prkKey := hkdfExtractSHA256(authSecret, sharedSecret)
	keyInfo := make([]byte, 0, len("WebPush: info\x00")+len(uaPublicBytes)+len(asPubBytes))
	keyInfo = append(keyInfo, []byte("WebPush: info\x00")...)
	keyInfo = append(keyInfo, uaPublicBytes...)
	keyInfo = append(keyInfo, asPubBytes...)
	ikm := hkdfExpandSHA256(prkKey, keyInfo, 32)

	salt := make([]byte, webPushSaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}

	// RFC 8188 Section 2.2:
	// PRK = HMAC-SHA-256(salt, IKM)
	// CEK = HMAC-SHA-256(PRK, "Content-Encoding: aes128gcm\0" || 0x01)[0:16]
	// NONCE = HMAC-SHA-256(PRK, "Content-Encoding: nonce\0" || 0x01)[0:12]
	prk := hkdfExtractSHA256(salt, ikm)
	cek := hkdfExpandSHA256(prk, []byte("Content-Encoding: aes128gcm\x00"), webPushCEKSize)
	nonce := hkdfExpandSHA256(prk, []byte("Content-Encoding: nonce\x00"), webPushNonceSize)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	// Delimit single final record with 0x02 per RFC 8188.
	recordPlain := make([]byte, len(plaintext)+1)
	copy(recordPlain, plaintext)
	recordPlain[len(plaintext)] = 0x02

	ciphertext := gcm.Seal(nil, nonce, recordPlain, nil)

	// Header: salt(16) || rs(4) || idlen(1) || keyid(65)
	header := make([]byte, 16+4+1+len(asPubBytes))
	copy(header[0:16], salt)
	binary.BigEndian.PutUint32(header[16:20], webPushRecordSize)
	header[20] = byte(len(asPubBytes))
	copy(header[21:], asPubBytes)

	out := make([]byte, 0, len(header)+len(ciphertext))
	out = append(out, header...)
	out = append(out, ciphertext...)
	return out, nil
}

func hkdfExtractSHA256(salt, ikm []byte) []byte {
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

func hkdfExpandSHA256(prk, info []byte, length int) []byte {
	var out []byte
	var prev []byte
	counter := byte(1)
	for len(out) < length {
		mac := hmac.New(sha256.New, prk)
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{counter})
		prev = mac.Sum(nil)
		out = append(out, prev...)
		counter++
	}
	return out[:length]
}

func parseVAPIDKeys(secret []byte, cfgPubKey string) (*ecdsa.PrivateKey, string, error) {
	if len(secret) == 0 {
		return nil, "", errors.New("vapid private key secret is required")
	}
	// A 32-byte secret is already the raw P-256 scalar (ecdh.PrivateKey.Bytes()).
	// Treat it as binary: trimming or base64-decoding would corrupt it.
	if len(secret) == 32 {
		return buildVAPIDKey(secret, cfgPubKey, "")
	}

	rawSecret := strings.TrimSpace(string(secret))
	if rawSecret == "" {
		return nil, "", errors.New("vapid private key secret is required")
	}

	var privBytes []byte
	var jsonPub string
	if strings.HasPrefix(rawSecret, "{") {
		var sj vapidSecretJSON
		if err := json.Unmarshal([]byte(rawSecret), &sj); err != nil {
			return nil, "", fmt.Errorf("decode vapid secret json: %w", err)
		}
		rawSecret = strings.TrimSpace(sj.PrivateKey)
		jsonPub = strings.TrimSpace(sj.PublicKey)
	}

	if strings.Contains(rawSecret, "-----BEGIN") {
		block, _ := pem.Decode([]byte(rawSecret))
		if block == nil {
			return nil, "", errors.New("invalid PEM vapid private key")
		}
		// Try PKCS8 or EC private key formats.
		if k, err := parseECPrivateKeyDER(block.Bytes); err == nil {
			pubUncompressed := encodeUncompressedP256(&k.PublicKey)
			pubB64 := strings.TrimSpace(cfgPubKey)
			if pubB64 == "" {
				pubB64 = jsonPub
			}
			if pubB64 == "" {
				pubB64 = base64.RawURLEncoding.EncodeToString(pubUncompressed)
			}
			return k, pubB64, nil
		}
		return nil, "", errors.New("unsupported PEM vapid private key")
	}

	if len(rawSecret) == 64 {
		if b, err := hex.DecodeString(rawSecret); err == nil {
			privBytes = b
		}
	}
	if len(privBytes) == 0 {
		b, err := decodeBase64Flexible(rawSecret)
		if err != nil {
			return nil, "", fmt.Errorf("decode vapid private key: %w", err)
		}
		privBytes = b
	}
	return buildVAPIDKey(privBytes, cfgPubKey, jsonPub)
}

// buildVAPIDKey converts a raw 32-byte P-256 scalar into an ECDSA private key and resolves
// the VAPID public key: explicit config wins over embedded JSON, else it is derived.
func buildVAPIDKey(privBytes []byte, cfgPubKey, jsonPub string) (*ecdsa.PrivateKey, string, error) {
	if len(privBytes) != 32 {
		return nil, "", fmt.Errorf("vapid private key must be 32-byte P-256 scalar, got %d bytes", len(privBytes))
	}
	ecdhKey, err := ecdh.P256().NewPrivateKey(privBytes)
	if err != nil {
		return nil, "", fmt.Errorf("invalid P-256 private key: %w", err)
	}
	pubUncompressed := ecdhKey.PublicKey().Bytes()
	if len(pubUncompressed) != 65 || pubUncompressed[0] != 0x04 {
		return nil, "", errors.New("unexpected uncompressed P-256 public key length")
	}
	privKey := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(pubUncompressed[1:33]),
			Y:     new(big.Int).SetBytes(pubUncompressed[33:65]),
		},
		D: new(big.Int).SetBytes(privBytes),
	}

	pubB64 := strings.TrimSpace(cfgPubKey)
	if pubB64 == "" {
		pubB64 = jsonPub
	}
	if pubB64 == "" {
		pubB64 = base64.RawURLEncoding.EncodeToString(pubUncompressed)
	}
	return privKey, pubB64, nil
}

func parseECPrivateKeyDER(der []byte) (*ecdsa.PrivateKey, error) {
	if key, err := x509.ParseECPrivateKey(der); err == nil {
		if key.Curve != elliptic.P256() {
			return nil, errors.New("EC key must use P-256 curve")
		}
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("PKCS8 key is not ECDSA")
	}
	if ecKey.Curve != elliptic.P256() {
		return nil, errors.New("EC key must use P-256 curve")
	}
	return ecKey, nil
}

func encodeUncompressedP256(pub *ecdsa.PublicKey) []byte {
	out := make([]byte, 65)
	out[0] = 0x04
	pub.X.FillBytes(out[1:33])
	pub.Y.FillBytes(out[33:65])
	return out
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.StdEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("invalid base64 encoding")
}
