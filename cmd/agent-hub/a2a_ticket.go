package main

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
)

// newA2ATicketIssuer selects the Delegation Ticket issuer at startup.
//
// Precedence: Ed25519 when configured, otherwise the legacy HS256 shared key
// (with a deprecation warning). If both are configured, Ed25519 wins. When
// neither is configured issuance stays disabled (fail closed); callers must
// treat a nil issuer as "A2A ticketing off".
func newA2ATicketIssuer(cfg Config, logger *slog.Logger) (orchestrator.TicketIssuer, error) {
	edKey := strings.TrimSpace(cfg.A2ATicketEd25519PrivateKey)
	hmacKey := strings.TrimSpace(cfg.A2ATicketKey)

	if edKey != "" {
		privateKey, err := orchestrator.ParseEd25519TicketPrivateKey(edKey)
		if err != nil {
			return nil, fmt.Errorf("init A2A Ed25519 ticket issuer: %w", err)
		}
		issuer, err := orchestrator.NewEd25519TicketIssuer(privateKey, cfg.A2ATicketEd25519KeyID)
		if err != nil {
			return nil, fmt.Errorf("init A2A Ed25519 ticket issuer: %w", err)
		}
		if hmacKey != "" {
			logger.Warn("both Ed25519 and HS256 A2A ticket keys are configured; using Ed25519 and ignoring AGENT_MESH_A2A_TICKET_KEY")
		}
		logger.Info("A2A delegation tickets use EdDSA (Ed25519)", "kid", issuer.KeyID())
		return issuer, nil
	}

	if hmacKey != "" {
		issuer, err := orchestrator.NewHMACTicketIssuer([]byte(hmacKey), "a2a-ticket-v1")
		if err != nil {
			return nil, fmt.Errorf("init A2A HS256 ticket issuer: %w", err)
		}
		logger.Warn("A2A delegation tickets use deprecated HS256 shared key; migrate nodes to AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS")
		return issuer, nil
	}

	logger.Warn("A2A delegation ticket issuance disabled: neither AGENT_MESH_A2A_TICKET_ED25519_PRIVATE_KEY nor AGENT_MESH_A2A_TICKET_KEY is set")
	return nil, nil
}
