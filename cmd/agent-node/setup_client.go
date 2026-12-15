package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"strings"
	"time"

	"connectrpc.com/connect"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

type workspaceOption struct {
	ID   string
	Name string
}

type hubURLInfo struct {
	URL      string
	Loopback bool
	Warning  string
}

// isLoopbackHost matches localhost, 127.0.0.1 and ::1 (the documented
// development-only loopback set). Other loopback addresses stay remote and
// require HTTPS.
func isLoopbackHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func normalizeBaseURL(raw string) (string, *url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, errors.New("empty URL")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", nil, err
	}
	if parsed.Host == "" {
		return "", nil, errors.New("URL must include a host")
	}
	if parsed.User != nil {
		return "", nil, errors.New("URL must not include userinfo/credentials")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", nil, errors.New("URL must not include a query or fragment")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed.String(), parsed, nil
}

func parseHubURL(raw string) (hubURLInfo, error) {
	normalized, parsed, err := normalizeBaseURL(raw)
	if err != nil {
		return hubURLInfo{}, fmt.Errorf("invalid --hub URL: %w", err)
	}
	switch parsed.Scheme {
	case "http", "https":
	default:
		return hubURLInfo{}, fmt.Errorf("invalid --hub URL scheme %q (use https://, or http:// for loopback development)", parsed.Scheme)
	}
	loopback := isLoopbackHost(parsed.Hostname())
	if !loopback && parsed.Scheme != "https" {
		return hubURLInfo{}, errors.New("remote Hub URL must use https://; plaintext http:// is only allowed for localhost/127.0.0.1/::1 development")
	}
	out := hubURLInfo{URL: normalized, Loopback: loopback}
	if loopback && parsed.Scheme == "http" {
		out.Warning = "warning: using plaintext HTTP to a loopback Hub (local development only)"
	}
	return out, nil
}

func parseInternalURL(raw string) (string, error) {
	normalized, parsed, err := normalizeBaseURL(raw)
	if err != nil {
		return "", fmt.Errorf("invalid --internal-url: %w", err)
	}
	switch parsed.Scheme {
	case "http", "https":
	default:
		return "", fmt.Errorf("invalid --internal-url scheme %q (use http:// or https://)", parsed.Scheme)
	}
	return normalized, nil
}

func newSetupAuthClient(hubURL, token, workspaceID string, timeout time.Duration) authv1connect.AuthServiceClient {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	httpClient := &http.Client{Timeout: timeout}
	return authv1connect.NewAuthServiceClient(httpClient, hubURL,
		connect.WithInterceptors(&authInterceptor{token: token, workspaceID: workspaceID}))
}

func newSetupEnrollmentClient(hubURL, token, workspaceID string, timeout time.Duration) enrollmentv1connect.EnrollmentServiceClient {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	httpClient := &http.Client{Timeout: timeout}
	return enrollmentv1connect.NewEnrollmentServiceClient(httpClient, hubURL,
		connect.WithInterceptors(&authInterceptor{token: token, workspaceID: workspaceID}))
}

func newSetupHubControlClient(httpClient *http.Client, hubURL, token, workspaceID string) hubv1connect.HubControlServiceClient {
	return hubv1connect.NewHubControlServiceClient(httpClient, hubURL,
		connect.WithInterceptors(&authInterceptor{token: token, workspaceID: workspaceID}))
}

func setupLogin(ctx context.Context, hubURL string, opts *setupOptions, p *setupPrompter) (string, error) {
	email := strings.TrimSpace(opts.Email)
	if email == "" {
		var err error
		email, err = p.readLineVisible("Hub email: ")
		if err != nil {
			return "", fmt.Errorf("read email: %w", err)
		}
		email = strings.TrimSpace(email)
	}
	if email == "" {
		return "", errors.New("email is required")
	}
	password, err := p.readPassword("Hub password: ")
	if err != nil {
		return "", err
	}
	client := newSetupAuthClient(hubURL, "", "", 30*time.Second)
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := client.LoginLocal(callCtx, connect.NewRequest(&authv1.LoginLocalRequest{
		Email:             email,
		Password:          password,
		DeviceFingerprint: setupFingerprint(opts),
	}))
	if err != nil {
		return "", fmt.Errorf("login failed: %w", err)
	}
	accessToken := strings.TrimSpace(resp.Msg.GetAccessToken())
	if accessToken == "" {
		return "", errors.New("login succeeded but returned an empty access token")
	}
	return accessToken, nil
}

func setupListWorkspaces(ctx context.Context, hubURL, accessToken string) ([]workspaceOption, error) {
	client := newSetupAuthClient(hubURL, accessToken, "", 30*time.Second)
	var out []workspaceOption
	var pageToken string
	for page := 0; page < 20; page++ {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		resp, err := client.ListWorkspaces(callCtx, connect.NewRequest(&authv1.ListWorkspacesRequest{
			PageSize:  200,
			PageToken: pageToken,
		}))
		cancel()
		if err != nil {
			return nil, fmt.Errorf("list workspaces: %w", err)
		}
		for _, ws := range resp.Msg.GetWorkspaces() {
			out = append(out, workspaceOption{ID: ws.GetId(), Name: ws.GetName()})
		}
		pageToken = resp.Msg.GetNextPageToken()
		if pageToken == "" {
			return out, nil
		}
	}
	return out, errors.New("list workspaces: pagination limit exceeded")
}

func setupCreateEnrollmentToken(ctx context.Context, hubURL, accessToken, workspaceID, deviceName string) (string, error) {
	client := newSetupEnrollmentClient(hubURL, accessToken, workspaceID, 30*time.Second)
	note := "agent-node setup"
	if name := strings.TrimSpace(deviceName); name != "" {
		note = "agent-node setup: " + name
		if len(note) > 255 {
			note = note[:255]
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := client.CreateEnrollmentToken(callCtx, connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
		AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
		WorkspaceIds: []string{workspaceID},
		Note:         note,
		TtlSeconds:   int32(time.Hour.Seconds()),
	}))
	if err != nil {
		return "", fmt.Errorf("create enrollment token: %w", err)
	}
	token := strings.TrimSpace(resp.Msg.GetPlaintextToken())
	if token == "" {
		return "", errors.New("create enrollment token: Hub returned an empty token")
	}
	return token, nil
}

func setupJoinMesh(ctx context.Context, hubURL, enrollToken string, opts *setupOptions, kp wgKeyPair) (*enrollmentv1.JoinMeshResponse, error) {
	client := newSetupEnrollmentClient(hubURL, "", "", 30*time.Second)
	osInfo, _ := json.Marshal(map[string]string{
		"os":   runtime.GOOS,
		"arch": runtime.GOARCH,
	})
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := client.JoinMesh(callCtx, connect.NewRequest(&enrollmentv1.JoinMeshRequest{
		Token:             strings.TrimSpace(enrollToken),
		DeviceFingerprint: setupFingerprint(opts),
		Name:              setupDeviceName(opts),
		DeviceType:        enrollmentv1.DeviceType_DEVICE_TYPE_SERVER_NODE,
		WgPublicKey:       kp.PublicKey,
		OsInfoJson:        string(osInfo),
		CapabilitiesJson:  "{}",
		ProtocolVersion:   "v1",
	}))
	if err != nil {
		return nil, fmt.Errorf("join mesh: %w", err)
	}
	if strings.TrimSpace(resp.Msg.GetDeviceId()) == "" || strings.TrimSpace(resp.Msg.GetSessionToken()) == "" {
		return nil, errors.New("join mesh returned an empty device id or session token")
	}
	return resp.Msg, nil
}

func setupDeviceName(opts *setupOptions) string {
	if name := strings.TrimSpace(opts.Name); name != "" {
		return name
	}
	host, err := hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "agent-node"
	}
	return host
}

func setupFingerprint(opts *setupOptions) string {
	if fp := strings.TrimSpace(opts.Fingerprint); fp != "" {
		return fp
	}
	host, err := hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "host"
	}
	return "agent-node-" + host
}

// deviceTokenInfo is the non-secret subset decoded from a device JWT payload.
type deviceTokenInfo struct {
	ExpiresAt time.Time
	DeviceID  string
}

// inspectDeviceToken decodes the unverified JWT payload to read exp/did/typ.
// It never echoes token material in errors.
func inspectDeviceToken(token string) (deviceTokenInfo, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 || parts[1] == "" {
		return deviceTokenInfo{}, errors.New("device token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return deviceTokenInfo{}, errors.New("device token payload is not valid base64url")
	}
	var claims struct {
		Exp json.Number `json:"exp"`
		Did string      `json:"did"`
		Typ string      `json:"typ"`
	}
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.UseNumber()
	if err := dec.Decode(&claims); err != nil {
		return deviceTokenInfo{}, errors.New("device token payload is not valid JSON")
	}
	if claims.Typ != "" && claims.Typ != "device" {
		return deviceTokenInfo{}, fmt.Errorf("device token has unexpected typ %q", claims.Typ)
	}
	if claims.Exp == "" {
		return deviceTokenInfo{}, errors.New("device token has no exp claim")
	}
	expUnix, err := claims.Exp.Int64()
	if err != nil || expUnix <= 0 {
		return deviceTokenInfo{}, errors.New("device token has invalid exp claim")
	}
	return deviceTokenInfo{
		ExpiresAt: time.Unix(expUnix, 0).UTC(),
		DeviceID:  strings.TrimSpace(claims.Did),
	}, nil
}

func deviceTokenExpired(info deviceTokenInfo, now time.Time) bool {
	return !info.ExpiresAt.After(now)
}

func tokenExpiresAtFromJoin(resp *enrollmentv1.JoinMeshResponse, token string) string {
	if ts := resp.GetTokenExpiresAt(); ts != nil && ts.IsValid() {
		return ts.AsTime().UTC().Format(time.RFC3339)
	}
	if info, err := inspectDeviceToken(token); err == nil {
		return info.ExpiresAt.Format(time.RFC3339)
	}
	return ""
}

// connectivityPlan describes how the runtime reaches the Hub. Loopback Hub
// deployments talk directly to the local internal listener (no WireGuard);
// remote deployments use the join-returned WireGuard parameters with the
// in-process userspace tunnel and the public origin as WSS fallback.
type connectivityPlan struct {
	HubURL         string
	WGEnabled      bool
	WGHubPublicKey string
	WGHubEndpoint  string
	WGAssignedIP   string
	WGMeshCIDR     string
	FallbackURL    string
	FallbackPath   string
	PublicHubURL   string
}

func meshHubInternalURL(meshCIDR string) (string, error) {
	raw := strings.TrimSpace(meshCIDR)
	if raw == "" {
		raw = "10.66.0.0/16"
	}
	prefix, err := netip.ParsePrefix(raw)
	if err != nil || !prefix.Addr().Is4() {
		return "", fmt.Errorf("invalid mesh CIDR %q", raw)
	}
	bytes := prefix.Masked().Addr().As4()
	carry := uint16(1)
	for i := len(bytes) - 1; i >= 0; i-- {
		sum := uint16(bytes[i]) + carry
		bytes[i] = byte(sum)
		carry = sum >> 8
		if carry == 0 {
			break
		}
	}
	addr := netip.AddrFrom4(bytes)
	return "http://" + net.JoinHostPort(addr.String(), "7443"), nil
}

func buildFreshConnectivity(info hubURLInfo, opts *setupOptions, join *enrollmentv1.JoinMeshResponse) (connectivityPlan, error) {
	var explicitInternal string
	if strings.TrimSpace(opts.InternalURL) != "" {
		parsed, err := parseInternalURL(opts.InternalURL)
		if err != nil {
			return connectivityPlan{}, err
		}
		explicitInternal = parsed
	}
	if info.Loopback {
		internalURL := explicitInternal
		if internalURL == "" {
			internalURL = "http://127.0.0.1:7443"
		}
		return connectivityPlan{
			HubURL:       internalURL,
			WGEnabled:    false,
			PublicHubURL: info.URL,
		}, nil
	}

	hubPublicKey := strings.TrimSpace(join.GetHubPublicKey())
	hubEndpoint := strings.TrimSpace(join.GetHubEndpoint())
	assignedIP := strings.TrimSpace(join.GetAssignedIp())
	meshCIDR := strings.TrimSpace(join.GetMeshCidr())
	if meshCIDR == "" {
		meshCIDR = "10.66.0.0/16"
	}
	if hubPublicKey == "" || hubEndpoint == "" || assignedIP == "" {
		return connectivityPlan{}, errors.New("Hub join response did not include WireGuard parameters (hub_public_key, hub_endpoint, assigned_ip); configure the Hub WireGuard relay before enrolling remote nodes")
	}
	if err := wgclient.ValidatePublicKey(hubPublicKey); err != nil {
		return connectivityPlan{}, fmt.Errorf("Hub join response hub_public_key is invalid: %w", err)
	}
	if addr, err := netip.ParseAddr(assignedIP); err != nil || !addr.Is4() {
		return connectivityPlan{}, fmt.Errorf("Hub join response assigned_ip %q is not a valid IPv4 address", assignedIP)
	}
	if _, err := netip.ParsePrefix(meshCIDR); err != nil {
		return connectivityPlan{}, fmt.Errorf("Hub join response mesh_cidr %q is invalid: %w", meshCIDR, err)
	}
	internalURL := explicitInternal
	if internalURL == "" {
		derived, err := meshHubInternalURL(meshCIDR)
		if err != nil {
			return connectivityPlan{}, err
		}
		internalURL = derived
	}
	return connectivityPlan{
		HubURL:         internalURL,
		WGEnabled:      true,
		WGHubPublicKey: hubPublicKey,
		WGHubEndpoint:  hubEndpoint,
		WGAssignedIP:   assignedIP,
		WGMeshCIDR:     meshCIDR,
		FallbackURL:    info.URL,
		FallbackPath:   wgclient.TunnelDefaultPath,
		PublicHubURL:   info.URL,
	}, nil
}

// newSetupInternalHTTPClient builds the client used for internal-only device
// RPCs (RegisterWorktree/ListWorktrees). Loopback internal URLs talk directly;
// remote WireGuard deployments bring up the same userspace tunnel the daemon
// will use, so setup proves the dataplane before writing config.
func newSetupInternalHTTPClient(plan *connectivityPlan, kp wgKeyPair) (*http.Client, func(), error) {
	if plan == nil {
		return nil, nil, errors.New("missing connectivity plan")
	}
	internalURL := strings.TrimRight(strings.TrimSpace(plan.HubURL), "/")
	if internalURL == "" {
		return nil, nil, errors.New("internal Hub URL is empty")
	}
	parsed, err := url.Parse(internalURL)
	if err != nil || parsed.Host == "" {
		return nil, nil, fmt.Errorf("invalid internal Hub URL %q", internalURL)
	}
	if !plan.WGEnabled || isLoopbackHost(parsed.Hostname()) {
		// Setup only issues unary RPCs; the Hub internal listener also accepts
		// HTTP/1.1, so a plain client works for both h2c-capable Hubs and local
		// development/test listeners.
		return &http.Client{Timeout: 60 * time.Second}, func() {}, nil
	}
	cfg := &Config{
		WGEnabled:       true,
		WGPrivateKey:    kp.PrivateKey,
		WGHubPublicKey:  plan.WGHubPublicKey,
		WGHubEndpoint:   plan.WGHubEndpoint,
		WGAssignedIP:    plan.WGAssignedIP,
		WGMeshCIDR:      plan.WGMeshCIDR,
		WGInterfaceName: "agent-node-setup",
	}
	return newWireGuardHTTPClient(cfg)
}
