package orchestrator

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	// MaxDelegationDepth is the hard cap on nested cross-device delegations.
	MaxDelegationDepth = 5
	// DefaultDelegationTicketTTL is the default lifetime of a Delegation Ticket.
	DefaultDelegationTicketTTL = 5 * time.Minute
)

var (
	// ErrDelegationNotFound is returned when a delegation row does not exist.
	ErrDelegationNotFound = errors.New("orchestrator: delegation not found")
	// ErrDelegationDepthExceeded is returned when delegation_depth > MaxDelegationDepth.
	ErrDelegationDepthExceeded = errors.New("orchestrator: delegation depth exceeds maximum")
	// ErrDelegationCallChainCycle is returned when the call_chain is cyclic or forged.
	ErrDelegationCallChainCycle = errors.New("orchestrator: delegation call_chain is cyclic or forged")
	// ErrDelegationNoExecuteAccess is returned when the target device lacks execute access.
	ErrDelegationNoExecuteAccess = errors.New("orchestrator: target device has no execute access to workspace")
	// ErrDelegationConcurrencyLimit is returned when the target device is at max_concurrent_sessions.
	ErrDelegationConcurrencyLimit = errors.New("orchestrator: target device concurrency limit reached")
	// ErrDelegationBudgetReserve is returned when the parent session cannot reserve budget.
	ErrDelegationBudgetReserve = errors.New("orchestrator: delegation budget reservation failed")
	// ErrDelegationTicketInvalid is returned when a Delegation Ticket cannot be verified.
	ErrDelegationTicketInvalid = errors.New("orchestrator: delegation ticket invalid")
	// ErrDelegationTerminal is returned when a terminal delegation is mutated.
	ErrDelegationTerminal = errors.New("orchestrator: delegation is already terminal")
	// ErrDelegationTicketDisabled is returned when no A2A ticket key is configured.
	ErrDelegationTicketDisabled = errors.New("orchestrator: A2A delegation ticket issuance is disabled (AGENT_MESH_A2A_TICKET_KEY unset)")
)

// ValidateDelegationDepth rejects depths outside (0, MaxDelegationDepth].
func ValidateDelegationDepth(depth int) error {
	if depth < 1 || depth > MaxDelegationDepth {
		return fmt.Errorf("%w: got %d, want 1..%d", ErrDelegationDepthExceeded, depth, MaxDelegationDepth)
	}
	return nil
}

// ValidateCallChain verifies that chain contains no duplicates and does not
// already contain parentSessionID. A call_chain is a set of ancestor session
// IDs, so any duplicate (or re-adding the immediate parent) is a cycle attempt.
func ValidateCallChain(parentSessionID uuid.UUID, chain []uuid.UUID) error {
	if parentSessionID == uuid.Nil {
		return fmt.Errorf("%w: parent session id is nil", ErrDelegationCallChainCycle)
	}
	seen := make(map[uuid.UUID]struct{}, len(chain)+1)
	for _, id := range chain {
		if id == uuid.Nil {
			return fmt.Errorf("%w: nil element", ErrDelegationCallChainCycle)
		}
		if id == parentSessionID {
			return fmt.Errorf("%w: parent session %s present", ErrDelegationCallChainCycle, parentSessionID)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%w: duplicate %s", ErrDelegationCallChainCycle, id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// CanonicalCallChain returns parent ancestors followed by the parent session id.
func CanonicalCallChain(parentSessionID uuid.UUID, parentChain []uuid.UUID) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(parentChain)+1)
	for _, id := range parentChain {
		if id == uuid.Nil {
			return nil, fmt.Errorf("%w: nil ancestor", ErrDelegationCallChainCycle)
		}
		out = append(out, id)
	}
	out = append(out, parentSessionID)
	if err := ValidateCallChain(parentSessionID, out[:len(out)-1]); err != nil {
		return nil, err
	}
	return out, nil
}

// ClaimedCallChainMatches reports whether a caller-supplied chain equals the
// canonical chain. An empty caller chain is always accepted so callers do not
// need to know the parent's ancestry.
func ClaimedCallChainMatches(claimed, canonical []uuid.UUID) bool {
	if len(claimed) == 0 {
		return true
	}
	if len(claimed) != len(canonical) {
		return false
	}
	for i := range claimed {
		if claimed[i] != canonical[i] {
			return false
		}
	}
	return true
}

// CallChainContains reports whether any id in chain equals target.
func CallChainContains(chain []uuid.UUID, target uuid.UUID) bool {
	for _, id := range chain {
		if id == target {
			return true
		}
	}
	return false
}

// NormalizeCollaborationMode validates a proto string against the DB enum.
func NormalizeCollaborationMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case "", "delegate":
		return "delegate", nil
	case "handoff", "consult", "broadcast":
		return m, nil
	default:
		return "", fmt.Errorf("orchestrator: invalid collaboration_mode %q", mode)
	}
}

// normalizeLF converts CRLF to LF without touching lone CR bytes.
func normalizeLF(data []byte) []byte {
	if !bytesContainsCRLF(data) {
		return data
	}
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
			continue
		}
		out = append(out, data[i])
	}
	return out
}

func bytesContainsCRLF(data []byte) bool {
	for i := 0; i+1 < len(data); i++ {
		if data[i] == '\r' && data[i+1] == '\n' {
			return true
		}
	}
	return false
}

// detectCaseCollisions rejects path sets where two distinct paths differ only by
// case. The check is intentionally caller-supplied so it can cover both the
// incoming patch paths and files already present in the target repository.
func detectCaseCollisions(paths []string) error {
	seen := make(map[string]string, len(paths))
	for _, p := range paths {
		clean := strings.TrimPrefix(strings.TrimSpace(p), "./")
		if clean == "" {
			continue
		}
		lower := strings.ToLower(clean)
		if prev, ok := seen[lower]; ok && prev != clean {
			return fmt.Errorf("orchestrator: case collision between %q and %q", prev, clean)
		}
		seen[lower] = clean
	}
	return nil
}

func uuidToPG(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: id != uuid.Nil}
}

func uuidPtrToPG(id *uuid.UUID) pgtype.UUID {
	if id == nil || *id == uuid.Nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

func pgToUUID(id pgtype.UUID) uuid.UUID {
	if !id.Valid {
		return uuid.Nil
	}
	return uuid.UUID(id.Bytes)
}

func pgToUUIDPtr(id pgtype.UUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	v := uuid.UUID(id.Bytes)
	return &v
}

func uuidSliceToPG(ids []uuid.UUID) []pgtype.UUID {
	out := make([]pgtype.UUID, 0, len(ids))
	for _, id := range ids {
		out = append(out, uuidToPG(id))
	}
	return out
}

func pgSliceToUUID(ids []pgtype.UUID) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		out = append(out, pgToUUID(id))
	}
	return out
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}
