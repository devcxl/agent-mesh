package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
)

const (
	defaultPasskeyLabel = "Passkey"
	maxPasskeyLabelLen  = 64
	maxPasskeyJSONBytes = 64 << 10
)

// BeginPasskeyRegistration starts a WebAuthn registration ceremony for the
// authenticated user and persists the single-use challenge.
func (s *Service) BeginPasskeyRegistration(
	ctx context.Context,
	req *connect.Request[authv1.BeginPasskeyRegistrationRequest],
) (*connect.Response[authv1.BeginPasskeyRegistrationResponse], error) {
	p, err := s.passkeyUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.passkeyReady(); err != nil {
		return nil, err
	}
	if _, err := normalizePasskeyLabel(req.Msg.GetLabel()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	u, err := s.loadActiveUser(ctx, *p.UserID)
	if err != nil {
		return nil, err
	}
	creds, err := s.passkeyStore.ListByUser(ctx, u.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list passkey credentials: %w", err))
	}

	options, challenge, err := s.passkeyVerifier.BeginRegistration(ctx, s.passkeyRP, passkeyUserFromRow(u), creds)
	if err != nil {
		return nil, passkeyVerificationError(err)
	}
	if err := s.passkeyStore.Put(ctx, challenge); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("store passkey challenge: %w", err))
	}

	return connect.NewResponse(&authv1.BeginPasskeyRegistrationResponse{
		ChallengeId: challenge.ID.String(),
		OptionsJson: string(options.OptionsJSON),
	}), nil
}

// FinishPasskeyRegistration verifies the attestation response, persists the
// credential and returns its non-secret metadata.
func (s *Service) FinishPasskeyRegistration(
	ctx context.Context,
	req *connect.Request[authv1.FinishPasskeyRegistrationRequest],
) (*connect.Response[authv1.FinishPasskeyRegistrationResponse], error) {
	p, err := s.passkeyUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.passkeyReady(); err != nil {
		return nil, err
	}
	challengeID, err := parsePasskeyChallengeID(req.Msg.GetChallengeId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	credentialJSON, err := passkeyCredentialJSON(req.Msg.GetCredentialJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	label, err := normalizePasskeyLabel(req.Msg.GetLabel())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	challenge, err := s.passkeyStore.Consume(ctx, challengeID, ChallengeKindRegistration)
	if err != nil {
		return nil, passkeyChallengeError(err)
	}
	if challenge.UserID == nil || *challenge.UserID != *p.UserID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("passkey challenge belongs to another user"))
	}
	if challenge.RPID != s.passkeyRP.ID {
		return nil, passkeyVerificationError(fmt.Errorf("%w: challenge RP ID changed", ErrPasskeyVerificationFailed))
	}

	u, err := s.loadActiveUser(ctx, *p.UserID)
	if err != nil {
		return nil, err
	}
	cred, err := s.passkeyVerifier.FinishRegistration(ctx, s.passkeyRP, passkeyUserFromRow(u), challenge, RegistrationAttestation{
		ChallengeID:    challenge.ID,
		Label:          label,
		CredentialJSON: credentialJSON,
	})
	if err != nil {
		return nil, passkeyVerificationError(err)
	}
	cred.Label = label
	stored, err := s.passkeyStore.Insert(ctx, *cred)
	if err != nil {
		if errors.Is(err, ErrPasskeyCredentialExists) {
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("passkey credential is already registered"))
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("store passkey credential: %w", err))
	}

	return connect.NewResponse(&authv1.FinishPasskeyRegistrationResponse{
		Credential: passkeyCredentialToProto(stored),
	}), nil
}

// BeginPasskeyLogin resolves the account and offers its credentials.
func (s *Service) BeginPasskeyLogin(
	ctx context.Context,
	req *connect.Request[authv1.BeginPasskeyLoginRequest],
) (*connect.Response[authv1.BeginPasskeyLoginResponse], error) {
	if err := s.passkeyReady(); err != nil {
		return nil, err
	}
	email := normalizeEmail(req.Msg.GetEmail())
	if email == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("email is required for passkey login"))
	}

	var u userRow
	var creds []PasskeyCredential
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, err := getUserByEmailTx(ctx, tx, email)
		if err != nil {
			return err
		}
		u = row
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, passkeyLoginFailed()
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("resolve passkey user: %w", err))
	}
	if u.Status != "active" {
		return nil, passkeyLoginFailed()
	}
	creds, err = s.passkeyStore.ListByUser(ctx, u.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list passkey credentials: %w", err))
	}
	if len(creds) == 0 {
		return nil, passkeyLoginFailed()
	}

	options, challenge, err := s.passkeyVerifier.BeginAssertion(ctx, s.passkeyRP, &u.ID, creds)
	if err != nil {
		return nil, passkeyVerificationError(err)
	}
	if err := s.passkeyStore.Put(ctx, challenge); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("store passkey challenge: %w", err))
	}
	return connect.NewResponse(&authv1.BeginPasskeyLoginResponse{
		ChallengeId: challenge.ID.String(),
		OptionsJson: string(options.OptionsJSON),
	}), nil
}

// FinishPasskeyLogin verifies the assertion and issues session tokens bound to
// the supplied device, reusing LoginLocal's token/refresh machinery.
func (s *Service) FinishPasskeyLogin(
	ctx context.Context,
	req *connect.Request[authv1.FinishPasskeyLoginRequest],
) (*connect.Response[authv1.FinishPasskeyLoginResponse], error) {
	if err := s.passkeyReady(); err != nil {
		return nil, err
	}
	challengeID, err := parsePasskeyChallengeID(req.Msg.GetChallengeId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	credentialJSON, err := passkeyCredentialJSON(req.Msg.GetCredentialJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	credentialID, err := passkeyCredentialID(credentialJSON)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	challenge, err := s.passkeyStore.Consume(ctx, challengeID, ChallengeKindAssertion)
	if err != nil {
		return nil, passkeyChallengeError(err)
	}
	if challenge.UserID == nil {
		return nil, passkeyLoginFailed()
	}
	if challenge.RPID != s.passkeyRP.ID {
		return nil, passkeyVerificationError(fmt.Errorf("%w: challenge RP ID changed", ErrPasskeyVerificationFailed))
	}

	u, err := s.loadActiveUser(ctx, *challenge.UserID)
	if err != nil {
		return nil, err
	}
	cred, err := s.passkeyStore.GetByCredentialID(ctx, u.ID, credentialID)
	if err != nil {
		if errors.Is(err, ErrPasskeyCredentialNotFound) {
			return nil, passkeyLoginFailed()
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("load passkey credential: %w", err))
	}
	if cred.UserID != u.ID || cred.UserID != *challenge.UserID {
		return nil, passkeyLoginFailed()
	}

	newSignCount, err := s.passkeyVerifier.FinishAssertion(ctx, s.passkeyRP, challenge, cred, AssertionResponse{
		ChallengeID:    challenge.ID,
		CredentialID:   cred.CredentialID,
		CredentialJSON: credentialJSON,
	})
	if err != nil {
		return nil, passkeyVerificationError(err)
	}
	if err := s.passkeyStore.RecordUse(ctx, u.ID, cred.ID, cred.SignCount, newSignCount, s.now().UTC(), cred.BackupState); err != nil {
		if errors.Is(err, ErrPasskeySignCountRegression) {
			return nil, passkeyVerificationError(err)
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("update passkey usage: %w", err))
	}

	var accessToken, refreshToken string
	var expiresAt time.Time
	var userProto *authv1.User
	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, err := getUserByIDTx(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		if row.Status != "active" {
			return connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
		}
		dev, err := s.resolveOrCreateClientDeviceTx(ctx, tx, row.ID, req.Msg.GetDeviceId(), req.Msg.GetDeviceFingerprint())
		if err != nil {
			return err
		}
		accessToken, refreshToken, expiresAt, err = s.issueSessionTokensTx(ctx, tx, row, dev, uuid.New(), nil)
		if err != nil {
			return err
		}
		userProto = userRowToProto(row)
		return nil
	})
	if txErr != nil {
		var connectErr *connect.Error
		if errors.As(txErr, &connectErr) {
			return nil, connectErr
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("passkey login failed: %w", txErr))
	}

	return connect.NewResponse(&authv1.FinishPasskeyLoginResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    timestamppb.New(expiresAt),
		User:         userProto,
	}), nil
}

// ListPasskeys returns the authenticated user's credential metadata.
func (s *Service) ListPasskeys(
	ctx context.Context,
	_ *connect.Request[authv1.ListPasskeysRequest],
) (*connect.Response[authv1.ListPasskeysResponse], error) {
	p, err := s.passkeyUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.passkeyReady(); err != nil {
		return nil, err
	}
	creds, err := s.passkeyStore.ListByUser(ctx, *p.UserID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list passkeys: %w", err))
	}
	out := make([]*authv1.PasskeyCredential, 0, len(creds))
	for _, cred := range creds {
		out = append(out, passkeyCredentialToProto(cred))
	}
	return connect.NewResponse(&authv1.ListPasskeysResponse{Credentials: out}), nil
}

// DeletePasskey removes one of the authenticated user's credentials.
func (s *Service) DeletePasskey(
	ctx context.Context,
	req *connect.Request[authv1.DeletePasskeyRequest],
) (*connect.Response[authv1.DeletePasskeyResponse], error) {
	p, err := s.passkeyUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.passkeyReady(); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.Msg.GetPasskeyId()))
	if err != nil || id == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("valid passkey_id is required"))
	}
	deleted, err := s.passkeyStore.DeleteForUser(ctx, *p.UserID, id)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("delete passkey: %w", err))
	}
	if !deleted {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("passkey not found"))
	}
	return connect.NewResponse(&authv1.DeletePasskeyResponse{Deleted: true}), nil
}

func (s *Service) passkeyReady() error {
	if s.passkeyVerifier == nil || s.passkeyStore == nil || strings.TrimSpace(s.passkeyRP.ID) == "" {
		return connect.NewError(connect.CodeFailedPrecondition, ErrPasskeyNotConfigured)
	}
	return nil
}

func (s *Service) passkeyUserPrincipal(ctx context.Context) (Principal, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return Principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated user principal required"))
	}
	return p, nil
}

func (s *Service) loadActiveUser(ctx context.Context, userID uuid.UUID) (userRow, error) {
	var u userRow
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, err := getUserByIDTx(ctx, tx, userID)
		if err != nil {
			return err
		}
		u = row
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return userRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("user account is not available"))
	}
	if err != nil {
		return userRow{}, connect.NewError(connect.CodeInternal, fmt.Errorf("load user: %w", err))
	}
	if u.Status != "active" {
		return userRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
	}
	return u, nil
}

func passkeyUserFromRow(u userRow) PasskeyUser {
	return PasskeyUser{
		ID:          u.ID,
		Email:       connectx.DerefString(u.Email),
		DisplayName: u.DisplayName,
	}
}

func normalizePasskeyLabel(label string) (string, error) {
	trimmed := strings.TrimSpace(label)
	if trimmed == "" {
		return defaultPasskeyLabel, nil
	}
	if len(trimmed) > maxPasskeyLabelLen {
		return "", fmt.Errorf("passkey label exceeds %d characters", maxPasskeyLabelLen)
	}
	return trimmed, nil
}

func parsePasskeyChallengeID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("valid challenge_id is required")
	}
	return id, nil
}

func passkeyCredentialJSON(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("credential_json is required")
	}
	if len(trimmed) > maxPasskeyJSONBytes {
		return nil, errors.New("credential_json is too large")
	}
	if !json.Valid([]byte(trimmed)) {
		return nil, errors.New("credential_json must be valid JSON")
	}
	return []byte(trimmed), nil
}

// passkeyCredentialID extracts the base64url credential ID from a WebAuthn
// PublicKeyCredential JSON document without trusting any other field.
func passkeyCredentialID(credentialJSON []byte) ([]byte, error) {
	var doc struct {
		RawID string `json:"rawId"`
		ID    string `json:"id"`
	}
	if err := json.Unmarshal(credentialJSON, &doc); err != nil {
		return nil, errors.New("credential_json must be a WebAuthn PublicKeyCredential")
	}
	encoded := strings.TrimSpace(doc.RawID)
	if encoded == "" {
		encoded = strings.TrimSpace(doc.ID)
	}
	if encoded == "" {
		return nil, errors.New("credential_json is missing rawId")
	}
	id, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(id) == 0 {
		return nil, errors.New("credential_json rawId is not valid base64url")
	}
	return id, nil
}

func passkeyChallengeError(err error) error {
	switch {
	case errors.Is(err, ErrPasskeyChallengeNotFound), errors.Is(err, ErrPasskeyChallengeExpired):
		return connect.NewError(connect.CodeUnauthenticated, errors.New("passkey challenge is invalid or expired"))
	case errors.Is(err, ErrPasskeyVerificationFailed):
		return connect.NewError(connect.CodeUnauthenticated, errors.New("passkey challenge is invalid or expired"))
	default:
		return connect.NewError(connect.CodeInternal, fmt.Errorf("passkey challenge: %w", err))
	}
}

func passkeyVerificationError(err error) error {
	switch {
	case errors.Is(err, ErrPasskeySignCountRegression):
		return connect.NewError(connect.CodePermissionDenied, errors.New("passkey signature counter regression detected"))
	case errors.Is(err, ErrPasskeyVerificationFailed):
		return connect.NewError(connect.CodeUnauthenticated, errors.New("passkey verification failed"))
	case errors.Is(err, ErrPasskeyNotConfigured):
		return connect.NewError(connect.CodeFailedPrecondition, ErrPasskeyNotConfigured)
	default:
		return connect.NewError(connect.CodeInternal, fmt.Errorf("passkey verification: %w", err))
	}
}

func passkeyLoginFailed() error {
	// Deliberately identical for unknown user, disabled user and no credentials
	// so the public begin-login RPC cannot be used to enumerate accounts.
	return connect.NewError(connect.CodeUnauthenticated, errors.New("passkey login failed"))
}

func passkeyCredentialToProto(cred PasskeyCredential) *authv1.PasskeyCredential {
	out := &authv1.PasskeyCredential{
		Id:             cred.ID.String(),
		UserId:         cred.UserID.String(),
		CredentialId:   base64.RawURLEncoding.EncodeToString(cred.CredentialID),
		Label:          cred.Label,
		Transports:     append([]string(nil), cred.Transports...),
		BackupEligible: cred.BackupEligible,
		BackupState:    cred.BackupState,
		CreatedAt:      timestamppb.New(cred.CreatedAt),
	}
	if cred.LastUsedAt != nil {
		out.LastUsedAt = timestamppb.New(*cred.LastUsedAt)
	}
	return out
}
