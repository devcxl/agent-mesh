package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/admin"
	"github.com/devcxl/agent-mesh/internal/hub/auth/oidcprovider"
	"github.com/devcxl/agent-mesh/internal/hub/delegation"
	"github.com/devcxl/agent-mesh/internal/hub/gateway"
	"github.com/devcxl/agent-mesh/internal/hub/reaper"
	"github.com/devcxl/agent-mesh/internal/hub/taskboard"
)

// Config holds runtime configuration for agent-hub loaded from environment variables and flags.
type Config struct {
	DatabaseURL string

	// Auth & JWT
	JWTSigningKey string
	JWTIssuer     string
	// AllowLoopbackDeviceAuth bypasses the WireGuard peer-IP binding for
	// loopback device tokens. Test/E2E only; never enable on a reachable Hub.
	AllowLoopbackDeviceAuth bool

	// Passkey / WebAuthn relying party. Empty RP ID or origins disables the
	// optional passkey RPCs (they then fail FailedPrecondition) without
	// preventing the Hub from starting.
	PasskeyRPID    string
	PasskeyRPName  string
	PasskeyOrigins []string

	// A2A delegation tickets use independent signing material so worker nodes
	// never hold the Hub's user-JWT signing key. Ed25519 (EdDSA) is preferred;
	// A2ATicketKey is the legacy HS256 shared key. Empty keys disable issuance.
	A2ATicketKey               string
	A2ATicketEd25519PrivateKey string
	A2ATicketEd25519KeyID      string

	// Dual-plane listeners
	InternalAddr            string
	PublicAddr              string
	PublicTLSCertFile       string
	PublicTLSKeyFile        string
	ACMEDomains             []string
	ACMECacheDir            string
	ACMEEmail               string
	AllowInsecurePublicHTTP bool
	RateLimitRPS            float64
	RateLimitBurst          int
	MaxBodyBytes            int64
	TrustedProxyHeaders     bool

	// WireGuard relay
	WGEnabled       bool
	WGInterfaceName string
	WGUAPISocketDir string
	HubWGPublicKey  string
	HubWGEndpoint   string
	HubJoinURL      string

	// Web Push VAPID key pair (P-256). The private key can be base64, hex, PEM
	// or the JSON {"vapid_private_key":...} form. Empty disables Web Push unless
	// VAPIDAllowEphemeral is set for local development.
	VAPIDPublicKey      string
	VAPIDPrivateKey     string
	VAPIDAllowEphemeral bool

	// Object storage backend ("local", "s3", "r2", "minio")
	StorageBackend       string
	StorageLocalDir      string
	StorageLocalBaseURL  string
	StorageSigningSecret string
	S3Endpoint           string
	S3Region             string
	S3Bucket             string
	S3AccessKeyID        string
	S3SecretAccessKey    string
	S3SessionToken       string
	S3ForcePathStyle     bool
	// StorageGCInterval drives the object store garbage collector. Zero disables it.
	StorageGCInterval time.Duration

	// Reaper, flusher & queue dispatch
	ReaperInterval          time.Duration
	ReaperLimit             int32
	ReaperLeaseGraceSeconds int32
	BlockFlushInterval      time.Duration
	ShutdownTimeout         time.Duration
	// QueueDispatchInterval drives the offline queued-session dispatcher. Zero disables it.
	QueueDispatchInterval time.Duration
	// QueueMetricsInterval drives the DB queue-depth gauge collector. Zero disables it.
	QueueMetricsInterval time.Duration
	// UsageSnapshotSweepInterval drives the idle-workspace usage-period
	// snapshot sweep. Zero disables it.
	UsageSnapshotSweepInterval time.Duration

	// Long-term memory extraction. Extractor is deterministic or llm;
	// the llm path resolves a model catalog row and decrypts its provider secret.
	MemoryExtractor string
	MemoryModelID   string
	MemoryModelCode string
	MemoryProvider  string
	// Optional embedding pipeline (OpenAI-compatible providers only).
	MemoryEmbeddingModelID   string
	MemoryEmbeddingModelCode string
	MemoryEmbeddingProvider  string

	// OIDC (external identity provider) login configuration. A zero value
	// disables OIDC; a partial configuration fails ValidateServe.
	OIDC oidcprovider.OIDCConfig

	// Runtime operations & diagnostics
	AutoMigrate   bool
	LogLevel      string
	ParseWarnings []string

	// oidcConfigErr carries a parse/validation failure from LoadConfigFromEnv so
	// ValidateServe can fail closed with an actionable message.
	oidcConfigErr error
}

// LoadConfigFromEnv populates Config from environment variables with safe defaults.
func LoadConfigFromEnv() Config {
	oidcCfg, oidcErr := oidcprovider.LoadOIDCConfigFromEnv(os.Getenv)
	var warnings []string
	cfg := Config{
		DatabaseURL:                strings.TrimSpace(os.Getenv("DATABASE_URL")),
		JWTSigningKey:              strings.TrimSpace(os.Getenv("AGENT_MESH_JWT_SIGNING_KEY")),
		JWTIssuer:                  envOrDefault("AGENT_MESH_JWT_ISSUER", "agent-mesh-hub"),
		AllowLoopbackDeviceAuth:    envBoolWarn("AGENT_MESH_ALLOW_LOOPBACK_DEVICE_AUTH", false, &warnings),
		PasskeyRPID:                strings.TrimSpace(os.Getenv("AGENT_MESH_PASSKEY_RP_ID")),
		PasskeyRPName:              envOrDefault("AGENT_MESH_PASSKEY_RP_NAME", "Agent Mesh"),
		PasskeyOrigins:             splitCSV(os.Getenv("AGENT_MESH_PASSKEY_ORIGINS")),
		A2ATicketKey:               strings.TrimSpace(os.Getenv("AGENT_MESH_A2A_TICKET_KEY")),
		A2ATicketEd25519PrivateKey: strings.TrimSpace(os.Getenv("AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY")),
		A2ATicketEd25519KeyID:      strings.TrimSpace(os.Getenv("AGENT_MESH_A2A_TICKET_ED25519_KEY_ID")),
		InternalAddr:               envOrDefault("AGENT_MESH_INTERNAL_ADDR", gateway.DefaultInternalAddr),
		PublicAddr:                 envOrDefault("AGENT_MESH_PUBLIC_ADDR", gateway.DefaultPublicAddr),
		PublicTLSCertFile:          strings.TrimSpace(os.Getenv("AGENT_MESH_TLS_CERT")),
		PublicTLSKeyFile:           strings.TrimSpace(os.Getenv("AGENT_MESH_TLS_KEY")),
		ACMEDomains:                splitCSV(os.Getenv("AGENT_MESH_ACME_DOMAINS")),
		ACMECacheDir:               envOrDefault("AGENT_MESH_ACME_CACHE_DIR", "/var/lib/agent-mesh/acme"),
		ACMEEmail:                  strings.TrimSpace(os.Getenv("AGENT_MESH_ACME_EMAIL")),
		AllowInsecurePublicHTTP:    envBoolWarn("AGENT_MESH_ALLOW_INSECURE_HTTP", false, &warnings),
		RateLimitRPS:               envFloatWarn("AGENT_MESH_RATE_LIMIT_RPS", gateway.DefaultRateLimitRPS, &warnings),
		RateLimitBurst:             envIntWarn("AGENT_MESH_RATE_LIMIT_BURST", gateway.DefaultRateLimitBurst, &warnings),
		MaxBodyBytes:               envInt64Warn("AGENT_MESH_MAX_BODY_BYTES", gateway.DefaultMaxBodyBytes, &warnings),
		TrustedProxyHeaders:        envBoolWarn("AGENT_MESH_TRUSTED_PROXY_HEADERS", false, &warnings),
		WGEnabled:                  envBoolWarn("AGENT_MESH_WG_ENABLED", false, &warnings),
		WGInterfaceName:            envOrDefault("AGENT_MESH_WG_INTERFACE", "wg0"),
		WGUAPISocketDir:            envOrDefault("AGENT_MESH_WG_UAPI_DIR", "/var/run/wireguard"),
		HubWGPublicKey:             strings.TrimSpace(os.Getenv("AGENT_MESH_HUB_WG_PUBLIC_KEY")),
		HubWGEndpoint:              strings.TrimSpace(os.Getenv("AGENT_MESH_HUB_WG_ENDPOINT")),
		HubJoinURL:                 strings.TrimSpace(os.Getenv("AGENT_MESH_HUB_JOIN_URL")),
		VAPIDPublicKey:             strings.TrimSpace(os.Getenv("AGENT_MESH_VAPID_PUBLIC_KEY")),
		VAPIDPrivateKey:            strings.TrimSpace(os.Getenv("AGENT_MESH_VAPID_PRIVATE_KEY")),
		VAPIDAllowEphemeral:        envBoolWarn("AGENT_MESH_VAPID_ALLOW_EPHEMERAL", false, &warnings),
		StorageBackend:             strings.ToLower(envOrDefault("AGENT_MESH_STORAGE_BACKEND", "local")),
		StorageLocalDir:            envOrDefault("AGENT_MESH_STORAGE_LOCAL_DIR", "./data/objects"),
		StorageLocalBaseURL:        strings.TrimSpace(os.Getenv("AGENT_MESH_STORAGE_LOCAL_BASE_URL")),
		StorageSigningSecret:       strings.TrimSpace(os.Getenv("AGENT_MESH_STORAGE_SIGNING_SECRET")),
		S3Endpoint:                 strings.TrimSpace(os.Getenv("AGENT_MESH_S3_ENDPOINT")),
		S3Region:                   envOrDefault("AGENT_MESH_S3_REGION", "us-east-1"),
		S3Bucket:                   strings.TrimSpace(os.Getenv("AGENT_MESH_S3_BUCKET")),
		S3AccessKeyID:              strings.TrimSpace(os.Getenv("AGENT_MESH_S3_ACCESS_KEY_ID")),
		S3SecretAccessKey:          strings.TrimSpace(os.Getenv("AGENT_MESH_S3_SECRET_ACCESS_KEY")),
		S3SessionToken:             strings.TrimSpace(os.Getenv("AGENT_MESH_S3_SESSION_TOKEN")),
		S3ForcePathStyle:           envBoolWarn("AGENT_MESH_S3_FORCE_PATH_STYLE", false, &warnings),
		StorageGCInterval:          envDurationAllowZeroWarn("AGENT_MESH_STORAGE_GC_INTERVAL", time.Minute, &warnings),
		ReaperInterval:             envDurationWarn("AGENT_MESH_REAPER_INTERVAL", reaper.DefaultInterval, &warnings),
		QueueDispatchInterval:      envDurationAllowZeroWarn("AGENT_MESH_QUEUE_DISPATCH_INTERVAL", taskboard.DefaultQueueDispatchInterval, &warnings),
		QueueMetricsInterval:       envDurationAllowZeroWarn("AGENT_MESH_QUEUE_METRICS_INTERVAL", defaultQueueMetricsInterval, &warnings),
		UsageSnapshotSweepInterval: envDurationAllowZeroWarn("AGENT_MESH_USAGE_SNAPSHOT_SWEEP_INTERVAL", admin.DefaultUsageSnapshotSweepInterval, &warnings),
		ReaperLimit:                int32(envIntWarn("AGENT_MESH_REAPER_LIMIT", int(reaper.DefaultLimit), &warnings)),
		ReaperLeaseGraceSeconds:    int32(envIntWarn("AGENT_MESH_REAPER_LEASE_GRACE_SECONDS", int(reaper.DefaultLeaseGraceSeconds), &warnings)),
		BlockFlushInterval:         envDurationWarn("AGENT_MESH_BLOCK_FLUSH_INTERVAL", 750*time.Millisecond, &warnings),
		ShutdownTimeout:            envDurationWarn("AGENT_MESH_SHUTDOWN_TIMEOUT", gateway.DefaultShutdownTimeout, &warnings),
		MemoryExtractor:            strings.ToLower(envOrDefault("AGENT_MESH_MEMORY_EXTRACTOR", "deterministic")),
		MemoryModelID:              strings.TrimSpace(os.Getenv("AGENT_MESH_MEMORY_MODEL_ID")),
		MemoryModelCode:            strings.TrimSpace(os.Getenv("AGENT_MESH_MEMORY_MODEL_CODE")),
		MemoryProvider:             strings.TrimSpace(os.Getenv("AGENT_MESH_MEMORY_PROVIDER")),
		MemoryEmbeddingModelID:     strings.TrimSpace(os.Getenv("AGENT_MESH_MEMORY_EMBEDDING_MODEL_ID")),
		MemoryEmbeddingModelCode:   strings.TrimSpace(os.Getenv("AGENT_MESH_MEMORY_EMBEDDING_MODEL_CODE")),
		MemoryEmbeddingProvider:    strings.TrimSpace(os.Getenv("AGENT_MESH_MEMORY_EMBEDDING_PROVIDER")),
		AutoMigrate:                envBoolWarn("AGENT_MESH_AUTO_MIGRATE", false, &warnings),
		LogLevel:                   strings.ToLower(envOrDefault("AGENT_MESH_LOG_LEVEL", "info")),
		OIDC:                       oidcCfg,
		oidcConfigErr:              oidcErr,
	}
	cfg.ParseWarnings = warnings
	return cfg
}

// ValidateServe checks that required secrets and listeners for `agent-hub serve` are configured.
func (c Config) ValidateServe() error {
	if c.DatabaseURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	if len(c.JWTSigningKey) < 16 {
		return errors.New("AGENT_MESH_JWT_SIGNING_KEY must be at least 16 bytes")
	}
	if c.A2ATicketKey != "" && len(c.A2ATicketKey) < 16 {
		return errors.New("AGENT_MESH_A2A_TICKET_KEY must be at least 16 bytes when set")
	}
	if c.A2ATicketEd25519PrivateKey != "" {
		if _, err := delegation.ParseEd25519TicketPrivateKey(c.A2ATicketEd25519PrivateKey); err != nil {
			return fmt.Errorf("AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY is invalid: %w", err)
		}
	}
	if c.VAPIDPrivateKey == "" && c.VAPIDPublicKey != "" {
		return errors.New("AGENT_MESH_VAPID_PRIVATE_KEY is required when AGENT_MESH_VAPID_PUBLIC_KEY is set")
	}
	switch c.StorageBackend {
	case "local", "s3", "r2", "minio":
	default:
		return fmt.Errorf("unsupported AGENT_MESH_STORAGE_BACKEND %q", c.StorageBackend)
	}
	switch c.MemoryExtractor {
	case "", "deterministic", "llm":
	default:
		return fmt.Errorf("unsupported AGENT_MESH_MEMORY_EXTRACTOR %q (want deterministic|llm)", c.MemoryExtractor)
	}
	if c.MemoryEmbeddingModelID != "" {
		if _, err := uuid.Parse(strings.TrimSpace(c.MemoryEmbeddingModelID)); err != nil {
			return fmt.Errorf("AGENT_MESH_MEMORY_EMBEDDING_MODEL_ID is not a UUID: %w", err)
		}
	}
	if c.MemoryEmbeddingProvider != "" &&
		c.MemoryEmbeddingModelID == "" && c.MemoryEmbeddingModelCode == "" {
		return errors.New("AGENT_MESH_MEMORY_EMBEDDING_PROVIDER requires AGENT_MESH_MEMORY_EMBEDDING_MODEL_ID or AGENT_MESH_MEMORY_EMBEDDING_MODEL_CODE")
	}
	if (c.PublicTLSCertFile != "") != (c.PublicTLSKeyFile != "") {
		return errors.New("AGENT_MESH_TLS_CERT and AGENT_MESH_TLS_KEY must both be set")
	}
	if _, err := parseSlogLevel(c.LogLevel); err != nil {
		return err
	}
	if c.oidcConfigErr != nil {
		return fmt.Errorf("invalid OIDC configuration: %w", c.oidcConfigErr)
	}
	if err := c.OIDC.Validate(); err != nil {
		return fmt.Errorf("invalid OIDC configuration: %w", err)
	}
	return nil
}

func parseSlogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("unsupported log level %q (want debug|info|warn|error)", raw)
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func envBoolWarn(key string, fallback bool, warnings *[]string) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("%s=%q is not a valid boolean; using default %v", key, raw, fallback))
		return fallback
	}
	return v
}

func envIntWarn(key string, fallback int, warnings *[]string) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("%s=%q is not a valid integer; using default %d", key, raw, fallback))
		return fallback
	}
	return v
}

func envInt64Warn(key string, fallback int64, warnings *[]string) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("%s=%q is not a valid integer; using default %d", key, raw, fallback))
		return fallback
	}
	return v
}

func envFloat(key string, fallback float64) float64 {
	var ignored []string
	return envFloatWarn(key, fallback, &ignored)
}

func envFloatWarn(key string, fallback float64, warnings *[]string) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("%s=%q is not a valid number; using default %v", key, raw, fallback))
		return fallback
	}
	return v
}

// envDurationAllowZeroWarn mirrors envDurationWarn but treats an explicit "0" as a
// deliberate disable instead of falling back to the default.
func envDurationAllowZeroWarn(key string, fallback time.Duration, warnings *[]string) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := time.ParseDuration(raw)
	if err != nil || v < 0 {
		*warnings = append(*warnings, fmt.Sprintf("%s=%q is not a valid non-negative duration (e.g. 15s, 0); using default %s", key, raw, fallback))
		return fallback
	}
	return v
}

func envDurationWarn(key string, fallback time.Duration, warnings *[]string) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := time.ParseDuration(raw)
	if err != nil || v <= 0 {
		*warnings = append(*warnings, fmt.Sprintf("%s=%q is not a valid positive duration (e.g. 15s); using default %s", key, raw, fallback))
		return fallback
	}
	return v
}
