package gateway

import (
	"container/list"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/time/rate"

	a2av1connect "github.com/devcxl/agent-mesh/gen/proto/a2a/v1/a2av1connect"
	adminv1connect "github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/notification/v1/notificationv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/tagging/v1/taggingv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
)

const (
	DefaultInternalAddr      = "10.66.0.1:7443"
	DefaultPublicAddr        = "0.0.0.0:443"
	DefaultRateLimitRPS      = 50.0
	DefaultRateLimitBurst    = 100
	DefaultMaxBodyBytes      = 4 << 20 // 4 MiB
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultReadinessTimeout  = 2 * time.Second
	DefaultMaxLimiterEntries = 10000
	DefaultLimiterTTL        = 10 * time.Minute
)

// ReadinessChecker reports whether the process can serve traffic. Implementations
// must be cheap and bounded: the gateway enforces its own timeout and treats a
// nil error as ready. A non-nil error marks the process unready with component
// detail in the response body.
type ReadinessChecker interface {
	Check(ctx context.Context) error
}

// ServerDeps holds the ConnectRPC handlers and HTTP dependencies mounted by DualPlaneServer.
type ServerDeps struct {
	AuthService                authv1connect.AuthServiceHandler
	AdminService               adminv1connect.AdminServiceHandler
	EnrollmentService          enrollmentv1connect.EnrollmentServiceHandler
	VaultService               hubv1connect.VaultServiceHandler
	StorageService             hubv1connect.StorageServiceHandler
	HubControlService          hubv1connect.HubControlServiceHandler
	CheckpointService          hubv1connect.CheckpointServiceHandler
	ApprovalService            hubv1connect.ApprovalServiceHandler
	NotificationChannelService authv1connect.NotificationChannelServiceHandler
	NotificationService        notificationv1connect.NotificationServiceHandler
	TaskBoardService           taskv1connect.TaskBoardServiceHandler
	TaggingService             taggingv1connect.TaggingServiceHandler
	TaskGraphService           taskv1connect.TaskGraphServiceHandler
	BuiltinToolService         toolv1connect.BuiltinToolServiceHandler
	DelegationService          a2av1connect.DelegationServiceHandler
	LocalStorageHandler        http.Handler
	GatewayServer              *Server
	WebFS                      fs.FS
	Interceptors               []connect.Interceptor
	// WSSTunnelAuthenticator enables the 443/TCP WSS control-plane fallback tunnel on the
	// public plane when non-nil. The tunnel backend is the internal WireGuard-plane mux so
	// tunneled RPCs observe identical handlers, interceptors and db.Scope semantics.
	WSSTunnelAuthenticator TunnelAuthenticator
	// WSSTunnelConfig optionally overrides tunnel defaults. Backend and Authenticator are
	// always set by the dual-plane server.
	WSSTunnelConfig *TunnelConfig
	// Readiness is pinged by /readyz. It should only cover cheap, critical
	// dependencies (for example the database Ping). /healthz never calls it.
	// A nil checker makes /readyz report 503 (readiness is not configured).
	Readiness ReadinessChecker
}

// DualPlaneConfig configures the internal WireGuard plane and public HTTPS/TLS plane.
type DualPlaneConfig struct {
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
	ReadHeaderTimeout       time.Duration
	ReadinessTimeout        time.Duration
	MaxLimiterEntries       int
	LimiterTTL              time.Duration
	TrustedProxyHeaders     bool
	// TrustedProxyCIDRs lists the edge proxies whose X-Forwarded-For hops are
	// skipped when resolving the client IP. When empty, only the immediate peer
	// is treated as the trusted proxy and the right-most XFF entry is used, which
	// prevents clients from spoofing the left-most entry.
	TrustedProxyCIDRs []string
	Now               func() time.Time

	// trustedProxyPrefixes is TrustedProxyCIDRs parsed once in withDefaults.
	trustedProxyPrefixes []netip.Prefix
}

func (c DualPlaneConfig) withDefaults() DualPlaneConfig {
	if strings.TrimSpace(c.InternalAddr) == "" {
		c.InternalAddr = DefaultInternalAddr
	}
	if strings.TrimSpace(c.PublicAddr) == "" {
		c.PublicAddr = DefaultPublicAddr
	}
	if c.RateLimitRPS <= 0 {
		c.RateLimitRPS = DefaultRateLimitRPS
	}
	if c.RateLimitBurst <= 0 {
		c.RateLimitBurst = DefaultRateLimitBurst
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if c.ReadHeaderTimeout <= 0 {
		c.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if c.ReadinessTimeout <= 0 {
		c.ReadinessTimeout = DefaultReadinessTimeout
	}
	if c.MaxLimiterEntries <= 0 {
		c.MaxLimiterEntries = DefaultMaxLimiterEntries
	}
	if c.LimiterTTL <= 0 {
		c.LimiterTTL = DefaultLimiterTTL
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if len(c.TrustedProxyCIDRs) > 0 {
		c.trustedProxyPrefixes = parseTrustedProxyPrefixes(c.TrustedProxyCIDRs)
	}
	return c
}

// parseTrustedProxyPrefixes accepts CIDR strings and bare IPs. Invalid entries
// are ignored: an empty result degrades to the safe single-hop policy (use the
// right-most XFF entry) instead of trusting an unparsed range.
func parseTrustedProxyPrefixes(raw []string) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(raw))
	for _, entry := range raw {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			prefixes = append(prefixes, prefix.Masked())
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			addr = addr.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	return prefixes
}

// DualPlaneServer hosts the separated internal WireGuard RPC plane (10.66.0.1:7443)
// and public rate-limited/body-capped HTTPS plane (0.0.0.0:443).
type DualPlaneServer struct {
	cfg             DualPlaneConfig
	internalHandler http.Handler
	publicHandler   http.Handler
	internalServer  *http.Server
	publicServer    *http.Server
	publicTLSConfig *tls.Config
	autocertMgr     *autocert.Manager
	tunnel          *tunnelHandler
}

// NewDualPlaneServer constructs the internal and public muxes, guards, rate limiters,
// body size caps, and TLS/ACME configuration.
func NewDualPlaneServer(cfg DualPlaneConfig, deps ServerDeps) (*DualPlaneServer, error) {
	cfg = cfg.withDefaults()

	handlerOpts := make([]connect.HandlerOption, 0, 1)
	if len(deps.Interceptors) > 0 {
		handlerOpts = append(handlerOpts, connect.WithInterceptors(deps.Interceptors...))
	}

	gwServer := deps.GatewayServer
	if gwServer == nil {
		if srv, ok := deps.HubControlService.(*Server); ok {
			gwServer = srv
		}
	}

	internalMux := http.NewServeMux()
	publicMux := http.NewServeMux()

	healthHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	internalMux.Handle("/healthz", healthHandler)
	publicMux.Handle("/healthz", healthHandler)

	readinessHandler := newReadinessHandler(deps.Readiness, cfg.ReadinessTimeout)
	internalMux.Handle("/readyz", readinessHandler)
	publicMux.Handle("/readyz", readinessHandler)

	mountBoth := func(path string, h http.Handler) {
		internalMux.Handle(path, h)
		publicMux.Handle(path, h)
	}

	if deps.AuthService != nil {
		mountBoth(authv1connect.NewAuthServiceHandler(deps.AuthService, handlerOpts...))
	}
	if deps.AdminService != nil {
		mountBoth(adminv1connect.NewAdminServiceHandler(deps.AdminService, handlerOpts...))
	}
	if deps.EnrollmentService != nil {
		mountBoth(enrollmentv1connect.NewEnrollmentServiceHandler(deps.EnrollmentService, handlerOpts...))
	}
	if deps.VaultService != nil {
		mountBoth(hubv1connect.NewVaultServiceHandler(deps.VaultService, handlerOpts...))
	}
	if deps.StorageService != nil {
		mountBoth(hubv1connect.NewStorageServiceHandler(deps.StorageService, handlerOpts...))
	}
	if deps.CheckpointService != nil {
		mountBoth(hubv1connect.NewCheckpointServiceHandler(deps.CheckpointService, handlerOpts...))
	}
	if deps.ApprovalService != nil {
		mountBoth(hubv1connect.NewApprovalServiceHandler(deps.ApprovalService, handlerOpts...))
	}
	if deps.NotificationChannelService != nil {
		mountBoth(authv1connect.NewNotificationChannelServiceHandler(deps.NotificationChannelService, handlerOpts...))
	}
	if deps.NotificationService != nil {
		mountBoth(notificationv1connect.NewNotificationServiceHandler(deps.NotificationService, handlerOpts...))
	} else if deps.NotificationChannelService != nil || deps.AdminService != nil {
		mountBoth(notificationv1connect.NewNotificationServiceHandler(
			NewNotificationServiceAdapter(deps.NotificationChannelService, deps.AdminService),
			handlerOpts...,
		))
	}
	if deps.TaskBoardService != nil {
		mountBoth(taskv1connect.NewTaskBoardServiceHandler(deps.TaskBoardService, handlerOpts...))
	}
	if deps.TaggingService != nil {
		mountBoth(taggingv1connect.NewTaggingServiceHandler(deps.TaggingService, handlerOpts...))
	}
	if deps.TaskGraphService != nil {
		mountBoth(taskv1connect.NewTaskGraphServiceHandler(deps.TaskGraphService, handlerOpts...))
	}

	// A2A delegation (#21). Tickets are self-authenticating (HS256) and the global
	// auth interceptor still applies, so both planes can host the same handler.
	if deps.DelegationService != nil {
		mountBoth(a2av1connect.NewDelegationServiceHandler(deps.DelegationService, handlerOpts...))
	}

	if deps.HubControlService != nil {
		hubPath, hubHandler := hubv1connect.NewHubControlServiceHandler(deps.HubControlService, handlerOpts...)
		internalMux.Handle(hubPath, hubHandler)
		// On the public plane only the session read RPCs are exposed; node control RPCs are WG-only.
		publicMux.Handle(hubPath, guardPublicHubControl(hubHandler))
	}

	if deps.BuiltinToolService != nil {
		toolPath, toolHandler := toolv1connect.NewBuiltinToolServiceHandler(deps.BuiltinToolService, handlerOpts...)
		internalMux.Handle(toolPath, toolHandler)
		// The admin console's agent editor needs the read-only builtin catalog;
		// execution RPCs stay WG-only.
		publicMux.Handle(toolPath, guardPublicBuiltinTool(toolHandler))
	}

	if gwServer != nil {
		internalMux.HandleFunc("GET /v1/streams/sessions/{session_id}", gwServer.HandleSessionSSE)
		internalMux.HandleFunc("GET /v1/streams/workspaces/{workspace_id}/board", gwServer.HandleWorkspaceBoardSSE)
		publicMux.HandleFunc("GET /v1/streams/sessions/{session_id}", gwServer.HandleSessionSSE)
		publicMux.HandleFunc("GET /v1/streams/workspaces/{workspace_id}/board", gwServer.HandleWorkspaceBoardSSE)
	}

	if deps.LocalStorageHandler != nil {
		mountBoth("/objects", deps.LocalStorageHandler)
		mountBoth("/objects/", deps.LocalStorageHandler)
	}

	// Weak-network 443/TCP WSS control-plane fallback: mounted only when an authenticator is
	// configured, so the public plane is unchanged by default.
	var tunnelServer *tunnelHandler
	if deps.WSSTunnelAuthenticator != nil {
		tunnelCfg := TunnelConfig{}
		if deps.WSSTunnelConfig != nil {
			tunnelCfg = *deps.WSSTunnelConfig
		}
		tunnelCfg.Backend = http.Handler(internalMux)
		tunnelCfg.Authenticator = deps.WSSTunnelAuthenticator
		tunnelHTTP, tunnelErr := NewTunnelHandler(tunnelCfg)
		if tunnelErr != nil {
			return nil, tunnelErr
		}
		publicMux.Handle(TunnelPath, tunnelHTTP)
		if handler, ok := tunnelHTTP.(*tunnelHandler); ok {
			tunnelServer = handler
		}
	}

	// Static PWA / Web light-client fallback on public plane.
	publicMux.Handle("/", NewWebHandler(deps.WebFS))

	limiter := newKeyedRateLimiter(
		rate.Limit(cfg.RateLimitRPS),
		cfg.RateLimitBurst,
		cfg.MaxLimiterEntries,
		cfg.LimiterTTL,
		cfg.Now,
	)

	publicHandler := withPublicMiddlewares(publicMux, cfg, limiter)
	internalHandler := http.Handler(internalMux)

	// Enable unencrypted HTTP/2 (h2c) + HTTP/1.1 on internal WireGuard plane via Go stdlib Protocols.
	internalProtocols := new(http.Protocols)
	internalProtocols.SetHTTP1(true)
	internalProtocols.SetUnencryptedHTTP2(true)

	internalSrv := &http.Server{
		Addr:              cfg.InternalAddr,
		Handler:           internalHandler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		Protocols:         internalProtocols,
	}

	tlsCfg, acmeMgr, err := buildPublicTLSConfig(cfg)
	if err != nil {
		return nil, err
	}

	publicSrv := &http.Server{
		Addr:              cfg.PublicAddr,
		Handler:           publicHandler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		TLSConfig:         tlsCfg,
	}

	return &DualPlaneServer{
		cfg:             cfg,
		internalHandler: internalHandler,
		publicHandler:   publicHandler,
		internalServer:  internalSrv,
		publicServer:    publicSrv,
		publicTLSConfig: tlsCfg,
		autocertMgr:     acmeMgr,
		tunnel:          tunnelServer,
	}, nil
}

// InternalHandler returns the HTTP handler for the internal WireGuard plane (useful for httptest).
func (d *DualPlaneServer) InternalHandler() http.Handler {
	return d.internalHandler
}

// PublicHandler returns the HTTP handler for the public plane with rate/body/WG-only guards (useful for httptest).
func (d *DualPlaneServer) PublicHandler() http.Handler {
	return d.publicHandler
}

// newReadinessHandler builds the /readyz handler. It is deliberately separate
// from /healthz: liveness must stay cheap even while PostgreSQL is degraded, so
// probes can restart a wedged process without flapping on a transient DB blip.
// The response never echoes the underlying error (the public plane serves this
// endpoint too); it names the failed component instead.
func newReadinessHandler(check ReadinessChecker, timeout time.Duration) http.Handler {
	if timeout <= 0 {
		timeout = DefaultReadinessTimeout
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", http.MethodGet)
			writeConnectJSONError(w, http.StatusMethodNotAllowed, "invalid_argument", "method not allowed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if check == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unready","components":{"readiness":"not_configured"}}`))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		if err := check.Check(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unready","components":{"database":"unavailable"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
}

// Start binds and serves both the internal WireGuard listener and the public HTTPS/HTTP listener
// until ctx is cancelled or a listener exits with an unexpected error.
func (d *DualPlaneServer) Start(ctx context.Context) error {
	internalLn, err := net.Listen("tcp", d.cfg.InternalAddr)
	if err != nil {
		return fmt.Errorf("gateway: listen internal %s: %w", d.cfg.InternalAddr, err)
	}
	publicLn, err := net.Listen("tcp", d.cfg.PublicAddr)
	if err != nil {
		_ = internalLn.Close()
		return fmt.Errorf("gateway: listen public %s: %w", d.cfg.PublicAddr, err)
	}
	return d.ServeListeners(ctx, internalLn, publicLn)
}

// ServeListeners serves pre-bound internal and public listeners until ctx is cancelled or one fails.
func (d *DualPlaneServer) ServeListeners(ctx context.Context, internalLn, publicLn net.Listener) error {
	errCh := make(chan error, 2)

	go func() {
		err := d.internalServer.Serve(internalLn)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("gateway internal server: %w", err)
			return
		}
		errCh <- nil
	}()

	go func() {
		var err error
		if d.publicTLSConfig != nil {
			tlsLn := tls.NewListener(publicLn, d.publicTLSConfig)
			err = d.publicServer.Serve(tlsLn)
		} else {
			err = d.publicServer.Serve(publicLn)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("gateway public server: %w", err)
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

// Shutdown gracefully stops both internal and public HTTP servers.
func (d *DualPlaneServer) Shutdown(ctx context.Context) error {
	var errs []error
	// Hijacked WebSocket tunnels are invisible to http.Server.Shutdown; close
	// them explicitly so streaming RPCs see cancellation.
	if d.tunnel != nil {
		if err := d.tunnel.Close(); err != nil {
			errs = append(errs, fmt.Errorf("shutdown wss tunnel: %w", err))
		}
	}
	if d.publicServer != nil {
		if err := d.publicServer.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown public server: %w", err))
		}
	}
	if d.internalServer != nil {
		if err := d.internalServer.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown internal server: %w", err))
		}
	}
	return errors.Join(errs...)
}

func buildPublicTLSConfig(cfg DualPlaneConfig) (*tls.Config, *autocert.Manager, error) {
	if cfg.PublicTLSCertFile != "" || cfg.PublicTLSKeyFile != "" {
		if cfg.PublicTLSCertFile == "" || cfg.PublicTLSKeyFile == "" {
			return nil, nil, errors.New("gateway: both PublicTLSCertFile and PublicTLSKeyFile are required")
		}
		cert, err := tls.LoadX509KeyPair(cfg.PublicTLSCertFile, cfg.PublicTLSKeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("gateway: load TLS keypair: %w", err)
		}
		return &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"h2", "http/1.1"},
		}, nil, nil
	}

	if len(cfg.ACMEDomains) > 0 {
		cacheDir := strings.TrimSpace(cfg.ACMECacheDir)
		if cacheDir == "" {
			cacheDir = "/var/lib/agent-mesh/acme"
		}
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			return nil, nil, fmt.Errorf("gateway: create acme cache dir: %w", err)
		}
		mgr := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(cfg.ACMEDomains...),
			Cache:      autocert.DirCache(cacheDir),
			Email:      cfg.ACMEEmail,
		}
		tlsCfg := mgr.TLSConfig()
		tlsCfg.MinVersion = tls.VersionTLS12
		return tlsCfg, mgr, nil
	}

	if !cfg.AllowInsecurePublicHTTP {
		return nil, nil, errors.New("gateway: public plane requires TLS cert/key or ACME domains unless AllowInsecurePublicHTTP is set")
	}
	return nil, nil, nil
}

func isPublicAllowedHubControlProcedure(path string) bool {
	switch path {
	case hubv1connect.HubControlServiceSubscribeSessionStreamProcedure,
		hubv1connect.HubControlServiceListMessagesProcedure,
		hubv1connect.HubControlServiceListSessionsProcedure,
		// Interactive multi-turn sessions: a workspace writer appends follow-up
		// turns and closes the session from Web/Desktop. Node control RPCs
		// (SessionTurnEnd/WaitForTurn) stay internal.
		hubv1connect.HubControlServiceAppendUserMessageProcedure,
		hubv1connect.HubControlServiceCloseSessionProcedure:
		return true
	default:
		return false
	}
}

func guardPublicHubControl(next http.Handler) http.Handler {
	reject := rejectPublicInternalOnlyHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isPublicAllowedHubControlProcedure(r.URL.Path) {
			reject.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func rejectPublicInternalOnlyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeConnectJSONError(w, http.StatusForbidden, "permission_denied", "procedure requires internal WireGuard plane")
	})
}

func isPublicAllowedBuiltinToolProcedure(path string) bool {
	return path == toolv1connect.BuiltinToolServiceListBuiltinCatalogProcedure
}

func guardPublicBuiltinTool(next http.Handler) http.Handler {
	reject := rejectPublicInternalOnlyHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isPublicAllowedBuiltinToolProcedure(r.URL.Path) {
			reject.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withPublicMiddlewares(next http.Handler, cfg DualPlaneConfig, limiter *keyedRateLimiter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. Internal WireGuard-only RPC guard (defense-in-depth at outer middleware too).
		if (strings.HasPrefix(r.URL.Path, "/tool.v1.BuiltinToolService/") && !isPublicAllowedBuiltinToolProcedure(r.URL.Path)) ||
			(strings.HasPrefix(r.URL.Path, "/hub.v1.HubControlService/") && !isPublicAllowedHubControlProcedure(r.URL.Path)) {
			writeConnectJSONError(w, http.StatusForbidden, "permission_denied", "procedure requires internal WireGuard plane")
			return
		}

		// 2. IP + Token rate limiting via golang.org/x/time/rate.
		ipKey := extractClientIP(r, cfg.TrustedProxyHeaders, cfg.trustedProxyPrefixes)
		if !limiter.Allow("ip:" + ipKey) {
			w.Header().Set("Retry-After", "1")
			writeConnectJSONError(w, http.StatusTooManyRequests, "resource_exhausted", "rate limit exceeded")
			return
		}
		if tokKey := extractTokenLimiterKey(r); tokKey != "" {
			if !limiter.Allow("tok:" + tokKey) {
				w.Header().Set("Retry-After", "1")
				writeConnectJSONError(w, http.StatusTooManyRequests, "resource_exhausted", "token rate limit exceeded")
				return
			}
		}

		// 3. Request body size cap (exempting presigned local blob PUTs which enforce HMAC-signed expectedLen).
		isLocalBlobPut := r.Method == http.MethodPut && (r.URL.Path == "/objects" || strings.HasPrefix(r.URL.Path, "/objects/"))
		if !isLocalBlobPut && cfg.MaxBodyBytes > 0 {
			if r.ContentLength > cfg.MaxBodyBytes {
				writeConnectJSONError(w, http.StatusRequestEntityTooLarge, "resource_exhausted", fmt.Sprintf("request body exceeds %d bytes", cfg.MaxBodyBytes))
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxBodyBytes)
		}

		next.ServeHTTP(w, r)
	})
}

func writeConnectJSONError(w http.ResponseWriter, statusCode int, connectCode, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{
		Code:    connectCode,
		Message: message,
	})
}

// extractClientIP resolves the rate-limiter identity for a request.
//
// X-Forwarded-For is appended to, not rewritten, so the left-most entry is
// client-controlled and must never be trusted. Walk the header right-to-left:
// every hop that matches a configured trusted proxy CIDR is skipped, and the
// first address that is not a trusted proxy is the client. With no CIDRs
// configured, the immediate peer is the only trusted proxy, so the right-most
// valid entry is used.
func extractClientIP(r *http.Request, trustProxy bool, trusted []netip.Prefix) string {
	if trustProxy {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			entries := strings.Split(xff, ",")
			for i := len(entries) - 1; i >= 0; i-- {
				addr, err := netip.ParseAddr(strings.TrimSpace(entries[i]))
				if err != nil {
					continue
				}
				addr = addr.Unmap()
				if len(trusted) > 0 && isTrustedProxyAddr(addr, trusted) {
					continue
				}
				return addr.String()
			}
			// No usable entry: fall through to X-Real-IP / peer rather than
			// trusting a malformed header.
		}
		if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
			if addr, err := netip.ParseAddr(xrip); err == nil {
				addr = addr.Unmap()
				if len(trusted) == 0 || !isTrustedProxyAddr(addr, trusted) {
					return addr.String()
				}
			}
		}
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if ap, err := netip.ParseAddrPort(host); err == nil {
		return ap.Addr().Unmap().String()
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		if addr, err := netip.ParseAddr(h); err == nil {
			return addr.Unmap().String()
		}
		return h
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	if host == "" {
		return "unknown"
	}
	return host
}

func isTrustedProxyAddr(addr netip.Addr, trusted []netip.Prefix) bool {
	for _, prefix := range trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func extractTokenLimiterKey(r *http.Request) string {
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "Bearer ") {
		tok := strings.TrimSpace(authHdr[7:])
		if tok != "" {
			sum := sha256.Sum256([]byte(tok))
			return hex.EncodeToString(sum[:16])
		}
	}
	if devTok := strings.TrimSpace(r.Header.Get("X-Device-Token")); devTok != "" {
		sum := sha256.Sum256([]byte(devTok))
		return hex.EncodeToString(sum[:16])
	}
	return ""
}

type limiterEntry struct {
	key      string
	limiter  *rate.Limiter
	lastSeen time.Time
	elem     *list.Element
}

type keyedRateLimiter struct {
	mu         sync.Mutex
	rps        rate.Limit
	burst      int
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	entries    map[string]*limiterEntry
	lru        *list.List
}

func newKeyedRateLimiter(rps rate.Limit, burst, maxEntries int, ttl time.Duration, now func() time.Time) *keyedRateLimiter {
	return &keyedRateLimiter{
		rps:        rps,
		burst:      burst,
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        now,
		entries:    make(map[string]*limiterEntry),
		lru:        list.New(),
	}
}

func (l *keyedRateLimiter) Allow(key string) bool {
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	if ent, ok := l.entries[key]; ok {
		ent.lastSeen = now
		l.lru.MoveToFront(ent.elem)
		return ent.limiter.AllowN(now, 1)
	}

	l.evictExpiredLocked(now)
	for len(l.entries) >= l.maxEntries && l.lru.Len() > 0 {
		back := l.lru.Back()
		if back == nil {
			break
		}
		ev := back.Value.(*limiterEntry)
		l.lru.Remove(back)
		delete(l.entries, ev.key)
	}

	lim := rate.NewLimiter(l.rps, l.burst)
	ent := &limiterEntry{
		key:      key,
		limiter:  lim,
		lastSeen: now,
	}
	ent.elem = l.lru.PushFront(ent)
	l.entries[key] = ent
	return lim.AllowN(now, 1)
}

func (l *keyedRateLimiter) evictExpiredLocked(now time.Time) {
	for l.lru.Len() > 0 {
		back := l.lru.Back()
		if back == nil {
			return
		}
		ent := back.Value.(*limiterEntry)
		if now.Sub(ent.lastSeen) <= l.ttl {
			return
		}
		l.lru.Remove(back)
		delete(l.entries, ent.key)
	}
}
