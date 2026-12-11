package main

import (
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// passkeyServiceOption wires the production WebAuthn verifier and PostgreSQL
// store when the Relying Party is configured. Passkey is optional: an unset or
// invalid configuration logs a warning and leaves passkey RPCs failing with
// FailedPrecondition instead of failing Hub startup.
func passkeyServiceOption(cfg Config, pool *pgxpool.Pool, logger *slog.Logger) auth.ServiceOption {
	if cfg.PasskeyRPID == "" && len(cfg.PasskeyOrigins) == 0 {
		if logger != nil {
			logger.Info("passkey disabled: AGENT_MESH_PASSKEY_RP_ID and AGENT_MESH_PASSKEY_ORIGINS are unset")
		}
		return nil
	}

	verifier, err := auth.NewWebAuthnVerifier(auth.WebAuthnVerifierConfig{
		RPID:    cfg.PasskeyRPID,
		RPName:  cfg.PasskeyRPName,
		Origins: cfg.PasskeyOrigins,
	})
	if err != nil {
		// The error never contains secrets, only the RP ID/origin shape.
		if logger != nil {
			logger.Warn("passkey disabled: invalid relying party configuration", "error", err)
		}
		return nil
	}

	rp := auth.PasskeyRelyingParty{ID: cfg.PasskeyRPID, DisplayName: cfg.PasskeyRPName}
	if len(cfg.PasskeyOrigins) > 0 {
		rp.AllowedOrigin = cfg.PasskeyOrigins[0]
	}
	if logger != nil {
		logger.Info("passkey enabled",
			"rp_id", cfg.PasskeyRPID,
			"origins", len(cfg.PasskeyOrigins),
		)
	}
	return auth.WithPasskey(verifier, auth.NewDBPasskeyStore(pool), rp)
}
