package wgrelay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
)

const (
	defaultEnrollmentTokenTTL       = 15 * time.Minute
	maxEnrollmentTokenTTL           = 7 * 24 * time.Hour
	defaultSessionTokenTTL          = 24 * time.Hour
	defaultHandshakeRefreshInterval = 30 * time.Second
	defaultPeerStaleAfter           = 3 * defaultHandshakeRefreshInterval
	wireGuardKeyBytes               = 32
)

var (
	// ErrWireGuardUnsupportedOS is returned when invoking Linux WireGuard control on a non-Linux OS.
	ErrWireGuardUnsupportedOS = errors.New("wgrelay: wireguard OS control is only supported on linux")
)

// DeviceTokenIssuer mints authenticated device session JWTs.
// Wired to auth.JWTManager in Wave 3 (#14).
type DeviceTokenIssuer interface {
	IssueDeviceToken(deviceID uuid.UUID, authTokenVersion int32) (string, error)
}

// ActorExtractor extracts the authenticated user and/or device ID from request context.
type ActorExtractor func(ctx context.Context) (userID *uuid.UUID, deviceID *uuid.UUID)

// PeerSpec describes a WireGuard peer entry managed on the Hub relay interface.
type PeerSpec struct {
	PublicKey           string
	AllowedIP           netip.Prefix
	PersistentKeepalive int
}

// PeerHandshake represents the latest WireGuard handshake timestamp observed for a peer.
type PeerHandshake struct {
	PublicKey     string
	LastHandshake time.Time
}

// WireGuardManager abstracts Hub WireGuard interface peer mutations and handshake reads.
type WireGuardManager interface {
	SetPeer(ctx context.Context, peer PeerSpec) error
	RemovePeer(ctx context.Context, publicKey string) error
	SyncPeers(ctx context.Context, peers []PeerSpec) error
	ListHandshakes(ctx context.Context) ([]PeerHandshake, error)
}

// Config configures the Hub WireGuard relay and enrollment controller.
type Config struct {
	HubPublicKey             string
	HubEndpoint              string
	HubJoinURL               string
	InterfaceName            string
	UAPISocketDir            string
	DefaultTokenTTL          time.Duration
	SessionTokenTTL          time.Duration
	HandshakeRefreshInterval time.Duration
	// PeerStaleAfter marks a peer offline when neither a handshake nor last_seen_at is newer
	// than this window. Defaults to three handshake refresh intervals (90s).
	PeerStaleAfter time.Duration
	ACLConfig      ACLConfig
	ActorExtractor ActorExtractor
	// DisableKernelSync turns off WireGuard/nftables/conntrack mutation and
	// handshake polling. It is set when the Hub runs with WG disabled (for
	// example on a public-plane-only or unprivileged deployment): enrollment
	// still persists devices and issues tokens, but the OS dataplane is managed
	// elsewhere or not at all.
	DisableKernelSync bool
}

func (c Config) withDefaults() Config {
	if c.InterfaceName == "" {
		c.InterfaceName = DefaultWGInterface
	}
	if c.UAPISocketDir == "" {
		c.UAPISocketDir = "/var/run/wireguard"
	}
	if c.DefaultTokenTTL <= 0 {
		c.DefaultTokenTTL = defaultEnrollmentTokenTTL
	}
	if c.SessionTokenTTL <= 0 {
		c.SessionTokenTTL = defaultSessionTokenTTL
	}
	if c.HandshakeRefreshInterval <= 0 {
		c.HandshakeRefreshInterval = defaultHandshakeRefreshInterval
	}
	if c.PeerStaleAfter <= 0 {
		c.PeerStaleAfter = defaultPeerStaleAfter
	}
	c.ACLConfig = c.ACLConfig.withDefaults()
	if c.ACLConfig.InterfaceName == "" {
		c.ACLConfig.InterfaceName = c.InterfaceName
	}
	return c
}

// Controller implements enrollmentv1connect.EnrollmentServiceHandler and manages
// Hub WireGuard peers, IPAM allocation, nftables ACLs, conntrack flushing, and handshakes.
type Controller struct {
	pool      *pgxpool.Pool
	ipam      *IPAM
	wg        WireGuardManager
	nft       NFTablesApplier
	conntrack ConntrackFlusher
	issuer    DeviceTokenIssuer
	cfg       Config
	nowFn     func() time.Time

	// reconcileMu serializes DB state reads plus kernel reconciliation. RevokeDevice holds it
	// across commit -> peer removal -> conntrack flush -> wg_ip release so a concurrent
	// RefreshACL can never re-apply an older ruleset after a revocation.
	reconcileMu sync.Mutex
}

var _ enrollmentv1connect.EnrollmentServiceHandler = (*Controller)(nil)

// NewController constructs a WireGuard relay and enrollment Controller.
func NewController(
	pool *pgxpool.Pool,
	wg WireGuardManager,
	nft NFTablesApplier,
	conntrack ConntrackFlusher,
	issuer DeviceTokenIssuer,
	cfg Config,
) *Controller {
	cfg = cfg.withDefaults()
	if wg == nil {
		wg = &UAPIWireGuardManager{
			InterfaceName: cfg.InterfaceName,
			SocketDir:     cfg.UAPISocketDir,
		}
	}
	if nft == nil {
		nft = &ExecNFTablesApplier{}
	}
	if conntrack == nil {
		conntrack = &ExecConntrackFlusher{}
	}
	return &Controller{
		pool:      pool,
		ipam:      NewIPAM(),
		wg:        wg,
		nft:       nft,
		conntrack: conntrack,
		issuer:    issuer,
		cfg:       cfg,
		nowFn:     time.Now,
	}
}

// CreateEnrollmentToken generates a single-use SHA-256 hashed enrollment token.
// Requires an authenticated, authorized human owner/admin caller (fail-closed).
func (c *Controller) CreateEnrollmentToken(
	ctx context.Context,
	req *connect.Request[enrollmentv1.CreateEnrollmentTokenRequest],
) (*connect.Response[enrollmentv1.CreateEnrollmentTokenResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}

	callerUserID, callerDeviceID, err := c.requireHumanActor(ctx, "create enrollment tokens")
	if err != nil {
		return nil, err
	}

	msg := req.Msg

	aclRole, err := aclRoleToDB(msg.GetAclRole(), true)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	ttl := c.cfg.DefaultTokenTTL
	if msg.GetTtlSeconds() < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("ttl_seconds must be non-negative"))
	}
	if msg.GetTtlSeconds() > 0 {
		ttl = time.Duration(msg.GetTtlSeconds()) * time.Second
		if ttl > maxEnrollmentTokenTTL {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("ttl_seconds exceeds max (%d)", int(maxEnrollmentTokenTTL.Seconds())))
		}
	}

	wsIDs := make([]uuid.UUID, 0, len(msg.GetWorkspaceIds()))
	seenWS := make(map[uuid.UUID]struct{}, len(msg.GetWorkspaceIds()))
	for _, raw := range msg.GetWorkspaceIds() {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil || id == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid workspace_id %q", raw))
		}
		if _, dup := seenWS[id]; dup {
			continue
		}
		seenWS[id] = struct{}{}
		wsIDs = append(wsIDs, id)
	}

	var targetUserID *uuid.UUID
	if rawTarget := strings.TrimSpace(msg.GetTargetUserId()); rawTarget != "" {
		uid, err := uuid.Parse(rawTarget)
		if err != nil || uid == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid target_user_id %q", rawTarget))
		}
		targetUserID = &uid
	}

	var note *string
	if n := strings.TrimSpace(msg.GetNote()); n != "" {
		if len(n) > 255 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("note exceeds 255 characters"))
		}
		note = &n
	}

	plaintextToken, tokenHash, err := generateEnrollmentToken()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("generate enrollment token: %w", err))
	}

	now := c.nowFn().UTC()
	expiresAt := now.Add(ttl)

	var tokenID uuid.UUID
	err = db.WithSystemTx(ctx, c.pool, func(ctx context.Context, tx pgx.Tx) error {
		isSysAdmin, err := c.authorizeHumanCaller(ctx, tx, callerUserID, callerDeviceID)
		if err != nil {
			return err
		}

		if !isSysAdmin {
			if len(wsIDs) == 0 {
				return connect.NewError(connect.CodePermissionDenied, errors.New("workspace_ids required unless caller is system owner or admin"))
			}
			if aclRole == "owner_device" {
				return connect.NewError(connect.CodePermissionDenied, errors.New("only system owner or admin can mint owner_device enrollment tokens"))
			}
			if targetUserID != nil && *targetUserID != callerUserID {
				return connect.NewError(connect.CodePermissionDenied, errors.New("caller cannot mint enrollment token for another target_user_id"))
			}

			var adminWSCount int
			const qCheckWSAdmin = `
				SELECT count(DISTINCT wm.workspace_id)
				FROM workspace_members wm
				INNER JOIN workspaces w ON w.id = wm.workspace_id
				WHERE wm.user_id = $1
				  AND wm.workspace_id = ANY($2::uuid[])
				  AND wm.role IN ('owner', 'admin')
				  AND w.status = 'active'`
			if err := tx.QueryRow(ctx, qCheckWSAdmin, callerUserID, wsIDs).Scan(&adminWSCount); err != nil {
				return mapDBError(err, "verify workspace admin role")
			}
			if adminWSCount != len(wsIDs) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("caller must be owner or admin of every requested workspace"))
			}
		}

		const q = `
			INSERT INTO enrollment_tokens (
				token_hash, acl_role, note, created_by_device_id,
				created_by_user_id, target_user_id, workspace_ids, expires_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			RETURNING id`
		if err := tx.QueryRow(
			ctx, q,
			tokenHash, aclRole, note, callerDeviceID,
			callerUserID, targetUserID, wsIDs, expiresAt,
		).Scan(&tokenID); err != nil {
			return err
		}
		// Record the event (never the token or its hash). A token minted for
		// several workspaces produces one row per workspace; a system-only
		// token produces one global/system row.
		actor := audit.Actor{Type: audit.ActorUser, UserID: &callerUserID, DeviceID: callerDeviceID}
		payload := map[string]any{
			"acl_role":   aclRole,
			"expires_at": expiresAt.UTC().Format(time.RFC3339),
		}
		mint := func(workspaceID *uuid.UUID, sourceID string) error {
			return audit.RecordTx(ctx, tx, audit.Event{
				WorkspaceID:  workspaceID,
				Source:       audit.SourceDevice,
				EventType:    "device.enrollment_token_created",
				Actor:        actor,
				ResourceType: "enrollment_token",
				ResourceID:   &tokenID,
				Summary:      "enrollment token created",
				Payload:      payload,
				OccurredAt:   now,
				SourceID:     sourceID,
			})
		}
		if len(wsIDs) == 0 {
			return mint(nil, tokenID.String())
		}
		for _, wsID := range wsIDs {
			wsIDCopy := wsID
			if err := mint(&wsIDCopy, tokenID.String()+":"+wsID.String()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapDBError(err, "create enrollment token")
	}

	wsStrs := make([]string, len(wsIDs))
	for i, id := range wsIDs {
		wsStrs[i] = id.String()
	}

	joinTarget := strings.TrimSpace(c.cfg.HubJoinURL)
	if joinTarget == "" {
		if ep := strings.TrimSpace(c.cfg.HubEndpoint); ep != "" {
			if strings.Contains(ep, "://") {
				joinTarget = ep
			} else {
				joinTarget = "https://" + ep
			}
		} else {
			joinTarget = "<HUB_URL>"
		}
	}
	joinCmd := fmt.Sprintf("agent-node setup --hub %s --enroll-token %s", joinTarget, plaintextToken)

	return connect.NewResponse(&enrollmentv1.CreateEnrollmentTokenResponse{
		TokenId:        tokenID.String(),
		PlaintextToken: plaintextToken,
		AclRole:        dbToACLRole(aclRole),
		WorkspaceIds:   wsStrs,
		TargetUserId:   msg.GetTargetUserId(),
		ExpiresAt:      timestamppb.New(expiresAt),
		JoinCommand:    joinCmd,
	}), nil
}

// JoinMesh validates a single-use enrollment token, allocates a WireGuard mesh IP under
// pg_advisory_xact_lock, registers the device and pre-authorized workspaces, hot-adds
// the WireGuard peer, refreshes nftables ACLs, and returns a signed device session token.
func (c *Controller) JoinMesh(
	ctx context.Context,
	req *connect.Request[enrollmentv1.JoinMeshRequest],
) (*connect.Response[enrollmentv1.JoinMeshResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	if c.issuer == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("device token issuer is not configured"))
	}

	msg := req.Msg
	rawToken := strings.TrimSpace(msg.GetToken())
	if rawToken == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("token is required"))
	}
	fingerprint := strings.TrimSpace(msg.GetDeviceFingerprint())
	if fingerprint == "" || len(fingerprint) > 255 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("device_fingerprint must be 1..255 characters"))
	}
	name := strings.TrimSpace(msg.GetName())
	if name == "" || len(name) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name must be 1..128 characters"))
	}
	deviceType, err := deviceTypeToDB(msg.GetDeviceType())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	wgPubKey := strings.TrimSpace(msg.GetWgPublicKey())
	if err := ValidateWGPublicKey(wgPubKey); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	osInfoJSON := strings.TrimSpace(msg.GetOsInfoJson())
	if osInfoJSON == "" {
		osInfoJSON = "{}"
	} else if !json.Valid([]byte(osInfoJSON)) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("os_info_json must be valid JSON"))
	}
	capJSON := strings.TrimSpace(msg.GetCapabilitiesJson())
	if capJSON == "" {
		capJSON = "{}"
	} else if !json.Valid([]byte(capJSON)) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("capabilities_json must be valid JSON"))
	}
	protoVer := strings.TrimSpace(msg.GetProtocolVersion())
	if protoVer == "" {
		protoVer = "v1"
	}
	if len(protoVer) > 32 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("protocol_version exceeds 32 characters"))
	}
	builtinKeys := msg.GetSupportedBuiltinKeys()
	if builtinKeys == nil {
		builtinKeys = []string{}
	}

	tokenHash := hashTokenSHA256(rawToken)
	now := c.nowFn().UTC()

	var (
		deviceID         uuid.UUID
		assignedIP       netip.Addr
		assignedPrefix   netip.Prefix
		aclRole          string
		workspaceIDs     []uuid.UUID
		authTokenVersion int32
		sessionToken     string
	)

	err = db.WithSystemTx(ctx, c.pool, func(ctx context.Context, tx pgx.Tx) error {
		// 1. Validate single-use enrollment token.
		var (
			tokID           uuid.UUID
			tokRole         string
			tokUsedAt       *time.Time
			tokExpiresAt    time.Time
			tokCreatedByUID *uuid.UUID
			tokTargetUID    *uuid.UUID
			tokWorkspaceIDs []uuid.UUID
		)
		const qToken = `
			SELECT id, acl_role, used_at, expires_at, created_by_user_id, target_user_id, workspace_ids
			FROM enrollment_tokens
			WHERE token_hash = $1
			FOR UPDATE`
		if err := tx.QueryRow(ctx, qToken, tokenHash).Scan(
			&tokID, &tokRole, &tokUsedAt, &tokExpiresAt,
			&tokCreatedByUID, &tokTargetUID, &tokWorkspaceIDs,
		); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeUnauthenticated, errors.New("invalid enrollment token"))
			}
			return mapDBError(err, "lookup enrollment token")
		}

		if tokUsedAt != nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("enrollment token already used"))
		}
		if !tokExpiresAt.After(now) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("enrollment token expired"))
		}

		aclRole = tokRole
		workspaceIDs = tokWorkspaceIDs

		// 2. Serialize WireGuard IPAM allocation via pg_advisory_xact_lock.
		if err := c.ipam.AcquireLock(ctx, tx); err != nil {
			return connect.NewError(connect.CodeInternal, err)
		}

		// 3. Check if device_fingerprint already exists.
		var (
			existingID     uuid.UUID
			existingWGIP   *netip.Prefix
			existingPubKey *string
			foundExisting  bool
		)
		const qExisting = `
			SELECT id, wg_ip, wg_public_key
			FROM devices
			WHERE device_fingerprint = $1
			FOR UPDATE`
		err := tx.QueryRow(ctx, qExisting, fingerprint).Scan(&existingID, &existingWGIP, &existingPubKey)
		if err == nil {
			foundExisting = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return mapDBError(err, "lookup existing device")
		}

		if foundExisting && existingWGIP != nil && c.ipam.IsValidPeerIP(existingWGIP.Addr()) {
			assignedIP = existingWGIP.Addr().Unmap()
			assignedPrefix, _ = HostPrefix(assignedIP)
		} else {
			rows, err := tx.Query(ctx, `SELECT wg_ip FROM devices WHERE wg_ip IS NOT NULL ORDER BY wg_ip ASC`)
			if err != nil {
				return mapDBError(err, "list allocated wg ips")
			}
			var used []netip.Prefix
			for rows.Next() {
				var p netip.Prefix
				if scanErr := rows.Scan(&p); scanErr != nil {
					rows.Close()
					return mapDBError(scanErr, "scan allocated wg ip")
				}
				used = append(used, p)
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				rows.Close()
				return mapDBError(rowsErr, "iterate allocated wg ips")
			}
			rows.Close()

			assignedIP, err = c.ipam.AllocateNextFromPrefixes(used)
			if err != nil {
				return connect.NewError(connect.CodeResourceExhausted, err)
			}
			assignedPrefix, err = HostPrefix(assignedIP)
			if err != nil {
				return connect.NewError(connect.CodeInternal, err)
			}
		}

		if foundExisting {
			const qUpdateDevice = `
				UPDATE devices
				SET name                   = $2,
					device_type            = $3,
					acl_role               = $4,
					wg_ip                  = $5,
					wg_public_key          = $6,
					os_info                = $7::jsonb,
					capabilities           = $8::jsonb,
					status                 = 'online',
					last_seen_at           = $9,
					owner_user_id          = COALESCE($10, owner_user_id),
					auth_token_version     = auth_token_version + 1,
					protocol_version       = $11,
					supported_builtin_keys = $12
				WHERE id = $1
				RETURNING id, auth_token_version`
			if err := tx.QueryRow(
				ctx, qUpdateDevice,
				existingID, name, deviceType, aclRole,
				assignedPrefix, wgPubKey, []byte(osInfoJSON), []byte(capJSON),
				now, tokTargetUID, protoVer, builtinKeys,
			).Scan(&deviceID, &authTokenVersion); err != nil {
				return mapDBError(err, "update enrolled device")
			}
		} else {
			const qInsertDevice = `
				INSERT INTO devices (
					device_fingerprint, name, device_type, acl_role,
					wg_ip, wg_public_key, os_info, capabilities,
					status, last_seen_at, owner_user_id, protocol_version, supported_builtin_keys
				) VALUES (
					$1, $2, $3, $4,
					$5, $6, $7::jsonb, $8::jsonb,
					'online', $9, $10, $11, $12
				)
				RETURNING id, auth_token_version`
			if err := tx.QueryRow(
				ctx, qInsertDevice,
				fingerprint, name, deviceType, aclRole,
				assignedPrefix, wgPubKey, []byte(osInfoJSON), []byte(capJSON),
				now, tokTargetUID, protoVer, builtinKeys,
			).Scan(&deviceID, &authTokenVersion); err != nil {
				return mapDBError(err, "insert enrolled device")
			}
		}

		// 4. Mark enrollment token as used atomically.
		var consumedID uuid.UUID
		const qUseToken = `
			UPDATE enrollment_tokens
			SET used_at = $2, used_by_device_id = $3
			WHERE id = $1 AND used_at IS NULL
			RETURNING id`
		if err := tx.QueryRow(ctx, qUseToken, tokID, now, deviceID).Scan(&consumedID); err != nil {
			return mapDBError(err, "consume enrollment token")
		}

		// 5. Grant pre-authorized device_workspaces.
		accessMode := "execute"
		if aclRole == "readonly_client" {
			accessMode = "read_only"
		}
		const qGrantWS = `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (device_id, workspace_id) DO UPDATE
			SET access_mode        = EXCLUDED.access_mode,
				granted_by_user_id = COALESCE(EXCLUDED.granted_by_user_id, device_workspaces.granted_by_user_id)`
		for _, wsID := range workspaceIDs {
			if _, err := tx.Exec(ctx, qGrantWS, deviceID, wsID, accessMode, tokCreatedByUID); err != nil {
				return mapDBError(err, "grant device workspace")
			}
		}

		// 6. Issue device JWT session token before committing.
		sessionToken, err = c.issuer.IssueDeviceToken(deviceID, authTokenVersion)
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("issue device token: %w", err))
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Kernel state is reconciled only after the transaction commits, so a rollback can never
	// leave a peer or firewall rule that the database does not know about.
	if err := c.reconcile(ctx); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("reconcile wireguard relay state: %w", err))
	}

	wsStrs := make([]string, len(workspaceIDs))
	for i, id := range workspaceIDs {
		wsStrs[i] = id.String()
	}

	return connect.NewResponse(&enrollmentv1.JoinMeshResponse{
		DeviceId:       deviceID.String(),
		AssignedIp:     assignedIP.String(),
		MeshCidr:       MeshCIDR,
		HubPublicKey:   c.cfg.HubPublicKey,
		HubEndpoint:    c.cfg.HubEndpoint,
		SessionToken:   sessionToken,
		AclRole:        dbToACLRole(aclRole),
		WorkspaceIds:   wsStrs,
		TokenExpiresAt: timestamppb.New(now.Add(c.cfg.SessionTokenTTL)),
	}), nil
}

// RevokeDevice marks a device revoked, bumps auth_token_version, removes its WireGuard peer,
// refreshes nftables rules, and flushes active conntrack flows for its assigned IP.
// Requires an authenticated caller who is a system owner/admin, the device's owner_user_id,
// or an owner/admin of at least one workspace assigned to the device.
func (c *Controller) RevokeDevice(
	ctx context.Context,
	req *connect.Request[enrollmentv1.RevokeDeviceRequest],
) (*connect.Response[enrollmentv1.RevokeDeviceResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	callerUserID, callerDeviceID, err := c.requireHumanActor(ctx, "revoke devices")
	if err != nil {
		return nil, err
	}

	deviceID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetDeviceId()))
	if err != nil || deviceID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid device_id"))
	}

	now := c.nowFn().UTC()

	// Serialize with RefreshACL and other reconciles: the firewall ruleset must never be
	// rewritten from a snapshot taken before this revocation commits.
	c.reconcileMu.Lock()
	defer c.reconcileMu.Unlock()

	var (
		wgIP     *netip.Prefix
		wgPubKey *string
		status   string
	)
	err = db.WithSystemTx(ctx, c.pool, func(ctx context.Context, tx pgx.Tx) error {
		isSysAdmin, err := c.authorizeHumanCaller(ctx, tx, callerUserID, callerDeviceID)
		if err != nil {
			return err
		}

		var ownerUserID *uuid.UUID
		const qLock = `
			SELECT wg_ip, wg_public_key, status, owner_user_id
			FROM devices
			WHERE id = $1
			FOR UPDATE`
		if err := tx.QueryRow(ctx, qLock, deviceID).Scan(&wgIP, &wgPubKey, &status, &ownerUserID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("device not found"))
			}
			return mapDBError(err, "lock device for revocation")
		}

		authorized := isSysAdmin || (ownerUserID != nil && *ownerUserID == callerUserID)
		if !authorized {
			const qWSAdmin = `
				SELECT EXISTS (
					SELECT 1
					FROM device_workspaces dw
					INNER JOIN workspace_members wm ON wm.workspace_id = dw.workspace_id
					WHERE dw.device_id = $1
					  AND wm.user_id = $2
					  AND wm.role IN ('owner', 'admin')
				)`
			if err := tx.QueryRow(ctx, qWSAdmin, deviceID, callerUserID).Scan(&authorized); err != nil {
				return mapDBError(err, "check workspace admin permission for device revocation")
			}
		}
		if !authorized {
			return connect.NewError(connect.CodePermissionDenied, errors.New("caller is not authorized to revoke this device"))
		}

		if status != "revoked" {
			const qRevoke = `
				UPDATE devices
				SET status = 'revoked',
					auth_token_version = auth_token_version + 1
				WHERE id = $1`
			if _, err := tx.Exec(ctx, qRevoke, deviceID); err != nil {
				return mapDBError(err, "revoke device")
			}
			actor := audit.Actor{Type: audit.ActorUser, UserID: &callerUserID, DeviceID: callerDeviceID}
			grantWS, err := deviceWorkspaceIDsTx(ctx, tx, deviceID)
			if err != nil {
				return err
			}
			record := func(workspaceID *uuid.UUID, sourceID string) error {
				return audit.RecordTx(ctx, tx, audit.Event{
					WorkspaceID:  workspaceID,
					Source:       audit.SourceDevice,
					EventType:    "device.revoked",
					Actor:        actor,
					ResourceType: "device",
					ResourceID:   &deviceID,
					Summary:      "device revoked",
					OccurredAt:   now,
					SourceID:     sourceID,
				})
			}
			if len(grantWS) == 0 {
				if err := record(nil, deviceID.String()); err != nil {
					return err
				}
			}
			for _, wsID := range grantWS {
				wsIDCopy := wsID
				if err := record(&wsIDCopy, deviceID.String()+":"+wsID.String()); err != nil {
					return err
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Post-commit kernel reconciliation. Every step is idempotent, so a retry after a partial
	// failure converges instead of relying on the (already committed) transaction to roll back.
	// A Hub with the kernel dataplane disabled only clears the database row.
	if !c.cfg.DisableKernelSync {
		if wgPubKey != nil && *wgPubKey != "" {
			if err := c.wg.RemovePeer(ctx, *wgPubKey); err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("remove wg peer: %w", err))
			}
		}
		if wgIP != nil && wgIP.IsValid() {
			if err := c.conntrack.FlushPeerFlows(ctx, wgIP.Addr()); err != nil {
				// Keep wg_ip so a retry can flush again before the address is reused.
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("flush conntrack flows: %w", err))
			}
		}
	}
	if wgIP != nil && wgIP.IsValid() {
		if err := db.WithSystemTx(ctx, c.pool, func(ctx context.Context, tx pgx.Tx) error {
			// chk_devices_wg_config requires wg_ip and wg_public_key to be cleared together.
			_, err := tx.Exec(ctx, `UPDATE devices SET wg_ip = NULL, wg_public_key = NULL WHERE id = $1 AND status = 'revoked'`, deviceID)
			return err
		}); err != nil {
			return nil, mapDBError(err, "release revoked device wg_ip")
		}
	}
	if err := c.reconcileLocked(ctx); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("reconcile wireguard relay state: %w", err))
	}

	return connect.NewResponse(&enrollmentv1.RevokeDeviceResponse{
		Revoked:   true,
		DeviceId:  deviceID.String(),
		RevokedAt: timestamppb.New(now),
	}), nil
}

// deviceWorkspaceIDsTx returns the workspace ids currently granted to a device.
func deviceWorkspaceIDsTx(ctx context.Context, tx pgx.Tx, deviceID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT workspace_id FROM device_workspaces WHERE device_id = $1 ORDER BY workspace_id`, deviceID)
	if err != nil {
		return nil, mapDBError(err, "list device workspace grants")
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, mapDBError(err, "scan device workspace grant")
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (c *Controller) requireHumanActor(ctx context.Context, action string) (uuid.UUID, *uuid.UUID, error) {
	if c.cfg.ActorExtractor == nil {
		return uuid.Nil, nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication required"))
	}
	userID, deviceID := c.cfg.ActorExtractor(ctx)
	if userID != nil && *userID == uuid.Nil {
		userID = nil
	}
	if deviceID != nil && *deviceID == uuid.Nil {
		deviceID = nil
	}
	if userID == nil && deviceID == nil {
		return uuid.Nil, nil, connect.NewError(connect.CodeUnauthenticated, errors.New("unauthenticated caller"))
	}
	if userID == nil {
		return uuid.Nil, nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("human user authorization required to %s", action))
	}
	return *userID, deviceID, nil
}

func (c *Controller) authorizeHumanCaller(ctx context.Context, tx pgx.Tx, callerUserID uuid.UUID, callerDeviceID *uuid.UUID) (bool, error) {
	var sysRole, userStatus string
	if err := tx.QueryRow(ctx, `SELECT system_role, status FROM users WHERE id = $1`, callerUserID).Scan(&sysRole, &userStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, connect.NewError(connect.CodeUnauthenticated, errors.New("caller user not found"))
		}
		return false, mapDBError(err, "lookup caller user")
	}
	if userStatus != "active" {
		return false, connect.NewError(connect.CodePermissionDenied, errors.New("caller user is not active"))
	}
	if callerDeviceID != nil {
		var devStatus string
		if err := tx.QueryRow(ctx, `SELECT status FROM devices WHERE id = $1`, *callerDeviceID).Scan(&devStatus); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, connect.NewError(connect.CodeUnauthenticated, errors.New("caller device not found"))
			}
			return false, mapDBError(err, "lookup caller device")
		}
		if devStatus == "revoked" {
			return false, connect.NewError(connect.CodePermissionDenied, errors.New("caller device is revoked"))
		}
	}
	return sysRole == "owner" || sysRole == "admin", nil
}

// ReplayPeers reloads all non-revoked WireGuard peers and nftables ACL rules on Hub startup.
func (c *Controller) ReplayPeers(ctx context.Context) error {
	return c.reconcile(ctx)
}

// RefreshHandshakes polls WireGuard peer handshake timestamps and persists updates to PostgreSQL.
func (c *Controller) RefreshHandshakes(ctx context.Context) error {
	if c.cfg.DisableKernelSync {
		return nil
	}
	handshakes, err := c.wg.ListHandshakes(ctx)
	if err != nil {
		return fmt.Errorf("wgrelay: list handshakes: %w", err)
	}
	staleBefore := c.nowFn().UTC().Add(-c.cfg.PeerStaleAfter)

	return db.WithSystemTx(ctx, c.pool, func(ctx context.Context, tx pgx.Tx) error {
		const qUpdate = `
			UPDATE devices
			SET wg_last_handshake_at = $2,
				last_seen_at         = GREATEST(COALESCE(last_seen_at, $2), $2),
				status               = CASE WHEN status = 'offline' THEN 'online' ELSE status END
			WHERE wg_public_key = $1
			  AND status <> 'revoked'
			  AND (wg_last_handshake_at IS NULL OR wg_last_handshake_at < $2)`
		for _, hs := range handshakes {
			if hs.PublicKey == "" || hs.LastHandshake.IsZero() {
				continue
			}
			if _, err := tx.Exec(ctx, qUpdate, hs.PublicKey, hs.LastHandshake.UTC()); err != nil {
				return fmt.Errorf("wgrelay: update handshake for %s: %w", hs.PublicKey, err)
			}
		}

		// No handshake and no recent sighting means the peer is unreachable even though its
		// config row still exists. Mark it offline so routing/UI state does not claim liveness.
		const qStale = `
			UPDATE devices
			SET status = 'offline'
			WHERE status IN ('online', 'busy')
			  AND wg_public_key IS NOT NULL
			  AND COALESCE(wg_last_handshake_at, last_seen_at, TIMESTAMPTZ 'epoch') < $1`
		if _, err := tx.Exec(ctx, qStale, staleBefore); err != nil {
			return fmt.Errorf("wgrelay: mark stale peers offline: %w", err)
		}
		return nil
	})
}

// RefreshACL rebuilds and applies the `table inet agent_mesh` nftables ruleset from database state.
// It shares the reconciliation lock with RevokeDevice so an older snapshot cannot overwrite a
// newer firewall state.
func (c *Controller) RefreshACL(ctx context.Context) error {
	return c.reconcile(ctx)
}

// Start replays active peers on startup and refreshes wg_last_handshake_at every 30s until ctx is cancelled.
func (c *Controller) Start(ctx context.Context) error {
	if err := c.ReplayPeers(ctx); err != nil {
		return err
	}

	ticker := time.NewTicker(c.cfg.HandshakeRefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := c.RefreshHandshakes(ctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("wgrelay handshake refresh failed", slog.Any("error", err))
			}
		}
	}
}

// reconcile reads the committed relay state in one system-scoped transaction, then applies
// kernel state outside that transaction. The lock makes concurrent reconciles idempotent and
// ordered: each caller re-reads the latest committed rows before touching wg/nftables.
func (c *Controller) reconcile(ctx context.Context) error {
	c.reconcileMu.Lock()
	defer c.reconcileMu.Unlock()
	return c.reconcileLocked(ctx)
}

func (c *Controller) reconcileLocked(ctx context.Context) error {
	if c.cfg.DisableKernelSync {
		return nil
	}
	if c.pool == nil {
		return db.ErrNilPool
	}
	var (
		specs []PeerSpec
		peers []ACLPeer
	)
	err := db.WithSystemTx(ctx, c.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		specs, err = loadPeerSpecs(ctx, tx)
		if err != nil {
			return err
		}
		peers, err = loadACLPeers(ctx, tx)
		return err
	})
	if err != nil {
		return err
	}

	if err := c.wg.SyncPeers(ctx, specs); err != nil {
		return fmt.Errorf("wgrelay: sync wg peers: %w", err)
	}
	ruleset, err := BuildNFTablesRuleset(c.cfg.ACLConfig, peers)
	if err != nil {
		return err
	}
	if err := c.nft.ApplyRuleset(ctx, ruleset); err != nil {
		return fmt.Errorf("wgrelay: apply nftables acl: %w", err)
	}
	return nil
}

func loadPeerSpecs(ctx context.Context, tx pgx.Tx) ([]PeerSpec, error) {
	const qPeers = `
		SELECT wg_ip, wg_public_key
		FROM devices
		WHERE wg_ip IS NOT NULL
		  AND wg_public_key IS NOT NULL
		  AND status <> 'revoked'
		ORDER BY wg_ip ASC`
	rows, err := tx.Query(ctx, qPeers)
	if err != nil {
		return nil, fmt.Errorf("wgrelay: query active peers: %w", err)
	}
	defer rows.Close()
	var specs []PeerSpec
	for rows.Next() {
		var ip netip.Prefix
		var pubKey string
		if err := rows.Scan(&ip, &pubKey); err != nil {
			return nil, fmt.Errorf("wgrelay: scan active peer: %w", err)
		}
		specs = append(specs, PeerSpec{
			PublicKey: pubKey,
			AllowedIP: ip,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("wgrelay: iterate active peers: %w", err)
	}
	return specs, nil
}

func loadACLPeers(ctx context.Context, tx pgx.Tx) ([]ACLPeer, error) {
	const qDevices = `
		SELECT id, wg_ip, acl_role, status
		FROM devices
		WHERE wg_ip IS NOT NULL
		  AND status <> 'revoked'
		ORDER BY wg_ip ASC`
	rows, err := tx.Query(ctx, qDevices)
	if err != nil {
		return nil, fmt.Errorf("wgrelay: query acl devices: %w", err)
	}
	peerMap := make(map[uuid.UUID]*ACLPeer)
	var ordered []*ACLPeer
	for rows.Next() {
		var id uuid.UUID
		var ip netip.Prefix
		var role, status string
		if err := rows.Scan(&id, &ip, &role, &status); err != nil {
			rows.Close()
			return nil, fmt.Errorf("wgrelay: scan acl device: %w", err)
		}
		p := &ACLPeer{
			DeviceID: id,
			WGIP:     ip.Addr().Unmap(),
			ACLRole:  role,
			Status:   status,
		}
		peerMap[id] = p
		ordered = append(ordered, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("wgrelay: iterate acl devices: %w", err)
	}
	rows.Close()

	if len(ordered) == 0 {
		return nil, nil
	}

	const qWorkspaces = `
		SELECT dw.device_id, dw.workspace_id
		FROM device_workspaces dw
		INNER JOIN devices d ON d.id = dw.device_id
		WHERE d.status <> 'revoked' AND d.wg_ip IS NOT NULL`
	wsRows, err := tx.Query(ctx, qWorkspaces)
	if err != nil {
		return nil, fmt.Errorf("wgrelay: query device workspaces: %w", err)
	}
	for wsRows.Next() {
		var devID, wsID uuid.UUID
		if err := wsRows.Scan(&devID, &wsID); err != nil {
			wsRows.Close()
			return nil, fmt.Errorf("wgrelay: scan device workspace: %w", err)
		}
		if p, ok := peerMap[devID]; ok {
			p.WorkspaceIDs = append(p.WorkspaceIDs, wsID)
		}
	}
	if err := wsRows.Err(); err != nil {
		wsRows.Close()
		return nil, fmt.Errorf("wgrelay: iterate device workspaces: %w", err)
	}
	wsRows.Close()

	const qEndpoints = `
		SELECT de.device_id, de.port, de.protocol, de.service_type
		FROM device_endpoints de
		INNER JOIN devices d ON d.id = de.device_id
		WHERE d.status <> 'revoked' AND d.wg_ip IS NOT NULL
		ORDER BY de.port ASC`
	epRows, err := tx.Query(ctx, qEndpoints)
	if err != nil {
		return nil, fmt.Errorf("wgrelay: query device endpoints: %w", err)
	}
	for epRows.Next() {
		var devID uuid.UUID
		var port int32
		var proto, svcType string
		if err := epRows.Scan(&devID, &port, &proto, &svcType); err != nil {
			epRows.Close()
			return nil, fmt.Errorf("wgrelay: scan device endpoint: %w", err)
		}
		if p, ok := peerMap[devID]; ok {
			p.Endpoints = append(p.Endpoints, ACLEndpoint{
				Port:        port,
				Protocol:    proto,
				ServiceType: svcType,
			})
		}
	}
	if err := epRows.Err(); err != nil {
		epRows.Close()
		return nil, fmt.Errorf("wgrelay: iterate device endpoints: %w", err)
	}
	epRows.Close()

	out := make([]ACLPeer, len(ordered))
	for i, p := range ordered {
		out[i] = *p
	}
	return out, nil
}

// ValidateWGPublicKey verifies that pubKey is a standard base64-encoded non-zero 32-byte Curve25519 key.
func ValidateWGPublicKey(pubKey string) error {
	if pubKey == "" || len(pubKey) > 64 {
		return errors.New("wg_public_key must be non-empty and <= 64 characters")
	}
	raw, err := base64.StdEncoding.DecodeString(pubKey)
	if err != nil {
		return fmt.Errorf("wg_public_key invalid base64: %w", err)
	}
	if len(raw) != wireGuardKeyBytes {
		return fmt.Errorf("wg_public_key must decode to %d bytes, got %d", wireGuardKeyBytes, len(raw))
	}
	if _, err := ecdh.X25519().NewPublicKey(raw); err != nil {
		return fmt.Errorf("wg_public_key invalid X25519 key: %w", err)
	}
	var allZero bool = true
	for _, b := range raw {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return errors.New("wg_public_key must not be all zeros")
	}
	return nil
}

func base64KeyToHex(pubKey string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(pubKey)
	if err != nil || len(raw) != wireGuardKeyBytes {
		return "", fmt.Errorf("wgrelay: invalid wireguard key")
	}
	return hex.EncodeToString(raw), nil
}

func hexKeyToBase64(hexKey string) (string, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil || len(raw) != wireGuardKeyBytes {
		return "", fmt.Errorf("wgrelay: invalid hex wireguard key")
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

func generateEnrollmentToken() (plaintext string, sha256Hex string, err error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", err
	}
	plaintext = "mesh_enroll_" + base64.RawURLEncoding.EncodeToString(buf[:])
	return plaintext, hashTokenSHA256(plaintext), nil
}

func hashTokenSHA256(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

func aclRoleToDB(role enrollmentv1.AclRole, allowUnspecified bool) (string, error) {
	switch role {
	case enrollmentv1.AclRole_ACL_ROLE_UNSPECIFIED:
		if allowUnspecified {
			return "worker_node", nil
		}
		return "", errors.New("acl_role is required")
	case enrollmentv1.AclRole_ACL_ROLE_OWNER_DEVICE:
		return "owner_device", nil
	case enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE:
		return "worker_node", nil
	case enrollmentv1.AclRole_ACL_ROLE_MOBILE_CLIENT:
		return "mobile_client", nil
	case enrollmentv1.AclRole_ACL_ROLE_READONLY_CLIENT:
		return "readonly_client", nil
	default:
		return "", fmt.Errorf("unsupported acl_role %v", role)
	}
}

func dbToACLRole(role string) enrollmentv1.AclRole {
	switch role {
	case "owner_device":
		return enrollmentv1.AclRole_ACL_ROLE_OWNER_DEVICE
	case "worker_node":
		return enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE
	case "mobile_client":
		return enrollmentv1.AclRole_ACL_ROLE_MOBILE_CLIENT
	case "readonly_client":
		return enrollmentv1.AclRole_ACL_ROLE_READONLY_CLIENT
	default:
		return enrollmentv1.AclRole_ACL_ROLE_UNSPECIFIED
	}
}

func deviceTypeToDB(dt enrollmentv1.DeviceType) (string, error) {
	switch dt {
	case enrollmentv1.DeviceType_DEVICE_TYPE_DESKTOP:
		return "desktop", nil
	case enrollmentv1.DeviceType_DEVICE_TYPE_SERVER_NODE:
		return "server_node", nil
	case enrollmentv1.DeviceType_DEVICE_TYPE_MOBILE:
		return "mobile", nil
	case enrollmentv1.DeviceType_DEVICE_TYPE_WEB:
		return "web", nil
	case enrollmentv1.DeviceType_DEVICE_TYPE_WEARABLE:
		return "wearable", nil
	default:
		return "", fmt.Errorf("device_type is required and must be valid, got %v", dt)
	}
}

func mapDBError(err error, op string) error {
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%s: conflict (%s)", op, pgErr.ConstraintName))
		case "23503", "23514":
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: constraint failed (%s)", op, pgErr.ConstraintName))
		case "42501":
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: permission denied", op))
		}
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s: %w", op, err))
}

// UAPIWireGuardManager controls a WireGuard interface on Linux via its UAPI Unix domain
// socket (/var/run/wireguard/<iface>.sock) when available, or via the `wg` CLI otherwise.
type UAPIWireGuardManager struct {
	InterfaceName string
	SocketDir     string
	WGBinary      string
}

func (m *UAPIWireGuardManager) ifaceName() string {
	if m.InterfaceName == "" {
		return DefaultWGInterface
	}
	return m.InterfaceName
}

func (m *UAPIWireGuardManager) socketPath() string {
	dir := m.SocketDir
	if dir == "" {
		dir = "/var/run/wireguard"
	}
	return filepath.Join(dir, m.ifaceName()+".sock")
}

func (m *UAPIWireGuardManager) wgBin() string {
	if m.WGBinary == "" {
		return "wg"
	}
	return m.WGBinary
}

func (m *UAPIWireGuardManager) hasUAPISocket() bool {
	info, err := os.Stat(m.socketPath())
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// SetPeer adds or updates a single peer on the Hub WireGuard interface.
func (m *UAPIWireGuardManager) SetPeer(ctx context.Context, peer PeerSpec) error {
	if runtime.GOOS != "linux" {
		return ErrWireGuardUnsupportedOS
	}
	if err := ValidateWGPublicKey(peer.PublicKey); err != nil {
		return err
	}
	if !peer.AllowedIP.IsValid() {
		return errors.New("wgrelay: invalid peer allowed ip")
	}

	if m.hasUAPISocket() {
		hexKey, err := base64KeyToHex(peer.PublicKey)
		if err != nil {
			return err
		}
		var req strings.Builder
		req.WriteString("set=1\n")
		fmt.Fprintf(&req, "public_key=%s\n", hexKey)
		req.WriteString("replace_allowed_ips=true\n")
		fmt.Fprintf(&req, "allowed_ip=%s\n", peer.AllowedIP.String())
		if peer.PersistentKeepalive > 0 {
			fmt.Fprintf(&req, "persistent_keepalive_interval=%d\n", peer.PersistentKeepalive)
		}
		req.WriteString("\n")
		return m.sendUAPI(ctx, req.String())
	}

	args := []string{"set", m.ifaceName(), "peer", peer.PublicKey, "allowed-ips", peer.AllowedIP.String()}
	if peer.PersistentKeepalive > 0 {
		args = append(args, "persistent-keepalive", strconv.Itoa(peer.PersistentKeepalive))
	}
	return m.runWG(ctx, args...)
}

// RemovePeer removes a peer by public key from the Hub WireGuard interface.
func (m *UAPIWireGuardManager) RemovePeer(ctx context.Context, publicKey string) error {
	if runtime.GOOS != "linux" {
		return ErrWireGuardUnsupportedOS
	}
	if err := ValidateWGPublicKey(publicKey); err != nil {
		return err
	}

	if m.hasUAPISocket() {
		hexKey, err := base64KeyToHex(publicKey)
		if err != nil {
			return err
		}
		payload := fmt.Sprintf("set=1\npublic_key=%s\nremove=true\n\n", hexKey)
		return m.sendUAPI(ctx, payload)
	}

	return m.runWG(ctx, "set", m.ifaceName(), "peer", publicKey, "remove")
}

// SyncPeers replaces the interface's peer set with the provided active peers.
func (m *UAPIWireGuardManager) SyncPeers(ctx context.Context, peers []PeerSpec) error {
	if runtime.GOOS != "linux" {
		return ErrWireGuardUnsupportedOS
	}

	if m.hasUAPISocket() {
		var req strings.Builder
		req.WriteString("set=1\nreplace_peers=true\n")
		for _, peer := range peers {
			if err := ValidateWGPublicKey(peer.PublicKey); err != nil {
				return err
			}
			hexKey, err := base64KeyToHex(peer.PublicKey)
			if err != nil {
				return err
			}
			fmt.Fprintf(&req, "public_key=%s\n", hexKey)
			req.WriteString("replace_allowed_ips=true\n")
			fmt.Fprintf(&req, "allowed_ip=%s\n", peer.AllowedIP.String())
			if peer.PersistentKeepalive > 0 {
				fmt.Fprintf(&req, "persistent_keepalive_interval=%d\n", peer.PersistentKeepalive)
			}
		}
		req.WriteString("\n")
		return m.sendUAPI(ctx, req.String())
	}

	existing, err := m.ListHandshakes(ctx)
	if err != nil {
		// Without the current peer list we cannot safely remove stale peers; surface the error
		// rather than leaving revoked peers configured on the interface.
		return fmt.Errorf("wgrelay: list peers before sync: %w", err)
	}
	desired := make(map[string]struct{}, len(peers))
	for _, p := range peers {
		desired[p.PublicKey] = struct{}{}
	}
	for _, ex := range existing {
		if _, ok := desired[ex.PublicKey]; !ok {
			if remErr := m.RemovePeer(ctx, ex.PublicKey); remErr != nil {
				return remErr
			}
		}
	}
	for _, p := range peers {
		if err := m.SetPeer(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// ListHandshakes reads peer public keys and latest handshake timestamps.
func (m *UAPIWireGuardManager) ListHandshakes(ctx context.Context) ([]PeerHandshake, error) {
	if runtime.GOOS != "linux" {
		return nil, ErrWireGuardUnsupportedOS
	}

	if m.hasUAPISocket() {
		resp, err := m.roundTripUAPI(ctx, "get=1\n\n")
		if err != nil {
			return nil, err
		}
		return parseUAPIHandshakes(resp)
	}

	cmd := exec.CommandContext(ctx, m.wgBin(), "show", m.ifaceName(), "dump")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("wgrelay: wg show dump: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return parseWGShowDump(stdout.String())
}

func (m *UAPIWireGuardManager) runWG(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, m.wgBin(), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("wgrelay: wg %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (m *UAPIWireGuardManager) sendUAPI(ctx context.Context, payload string) error {
	resp, err := m.roundTripUAPI(ctx, payload)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(resp, "\n") {
		if val, ok := strings.CutPrefix(line, "errno="); ok {
			if code, parseErr := strconv.Atoi(strings.TrimSpace(val)); parseErr == nil && code != 0 {
				return fmt.Errorf("wgrelay: uapi errno=%d", code)
			}
		}
	}
	return nil
}

func (m *UAPIWireGuardManager) roundTripUAPI(ctx context.Context, payload string) (string, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", m.socketPath())
	if err != nil {
		return "", fmt.Errorf("wgrelay: dial uapi %s: %w", m.socketPath(), err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write([]byte(payload)); err != nil {
		return "", fmt.Errorf("wgrelay: write uapi: %w", err)
	}

	var buf bytes.Buffer
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := scanner.Text()
		buf.WriteString(line)
		buf.WriteByte('\n')
		if line == "" {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("wgrelay: read uapi: %w", err)
	}
	return buf.String(), nil
}

func parseUAPIHandshakes(uapiOutput string) ([]PeerHandshake, error) {
	var out []PeerHandshake
	var curKey string
	var curSec, curNsec int64
	flush := func() {
		if curKey == "" {
			return
		}
		var ts time.Time
		if curSec > 0 || curNsec > 0 {
			ts = time.Unix(curSec, curNsec).UTC()
		}
		out = append(out, PeerHandshake{
			PublicKey:     curKey,
			LastHandshake: ts,
		})
		curKey = ""
		curSec = 0
		curNsec = 0
	}

	for _, line := range strings.Split(uapiOutput, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "errno":
			if code, err := strconv.Atoi(v); err == nil && code != 0 {
				return nil, fmt.Errorf("wgrelay: uapi get errno=%d", code)
			}
		case "public_key":
			flush()
			b64, err := hexKeyToBase64(v)
			if err == nil {
				curKey = b64
			}
		case "last_handshake_time_sec":
			curSec, _ = strconv.ParseInt(v, 10, 64)
		case "last_handshake_time_nsec":
			curNsec, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	flush()
	return out, nil
}

func parseWGShowDump(dump string) ([]PeerHandshake, error) {
	var out []PeerHandshake
	lines := strings.Split(strings.TrimSpace(dump), "\n")
	// First line in `wg show <iface> dump` is the interface line (4 fields); peer lines have 8 fields.
	for i, line := range lines {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 5 {
			continue
		}
		pubKey := fields[0]
		sec, err := strconv.ParseInt(fields[4], 10, 64)
		if err != nil {
			continue
		}
		var ts time.Time
		if sec > 0 {
			ts = time.Unix(sec, 0).UTC()
		}
		out = append(out, PeerHandshake{
			PublicKey:     pubKey,
			LastHandshake: ts,
		})
	}
	return out, nil
}

// MemoryWireGuardManager is an in-memory WireGuardManager fake for unprivileged tests.
type MemoryWireGuardManager struct {
	mu         sync.RWMutex
	Peers      map[string]PeerSpec
	Handshakes map[string]time.Time
	Events     []string
	SetErr     error
	RemoveErr  error
	SyncErr    error
	ListErr    error
}

// NewMemoryWireGuardManager creates a new in-memory WireGuardManager.
func NewMemoryWireGuardManager() *MemoryWireGuardManager {
	return &MemoryWireGuardManager{
		Peers:      make(map[string]PeerSpec),
		Handshakes: make(map[string]time.Time),
	}
}

func (m *MemoryWireGuardManager) SetPeer(_ context.Context, peer PeerSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.SetErr != nil {
		return m.SetErr
	}
	m.Peers[peer.PublicKey] = peer
	m.Events = append(m.Events, "set:"+peer.PublicKey)
	return nil
}

func (m *MemoryWireGuardManager) RemovePeer(_ context.Context, publicKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.RemoveErr != nil {
		return m.RemoveErr
	}
	delete(m.Peers, publicKey)
	delete(m.Handshakes, publicKey)
	m.Events = append(m.Events, "remove:"+publicKey)
	return nil
}

func (m *MemoryWireGuardManager) SyncPeers(_ context.Context, peers []PeerSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.SyncErr != nil {
		return m.SyncErr
	}
	m.Peers = make(map[string]PeerSpec, len(peers))
	for _, p := range peers {
		m.Peers[p.PublicKey] = p
	}
	m.Events = append(m.Events, fmt.Sprintf("sync:%d", len(peers)))
	return nil
}

func (m *MemoryWireGuardManager) ListHandshakes(_ context.Context) ([]PeerHandshake, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.ListErr != nil {
		return nil, m.ListErr
	}
	out := make([]PeerHandshake, 0, len(m.Peers))
	for pub := range m.Peers {
		out = append(out, PeerHandshake{
			PublicKey:     pub,
			LastHandshake: m.Handshakes[pub],
		})
	}
	return out, nil
}
