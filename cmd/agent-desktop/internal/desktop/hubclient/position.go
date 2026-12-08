package hubclient

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Board positions are exact fixed-point NUMERIC(20,10) ordering values, the
// same representation the Hub uses (internal/hub/orchestrator/board_position.go).
// The desktop only needs the wire-level arithmetic: a midpoint between two
// neighbours, an append step after the tail, and a numeric comparison for
// client-side ordering. Values are scaled by 10^10 so 1 unit is
// 0.0000000001.
const (
	positionScale     = 10
	positionScaleUnit = 10_000_000_000
	positionStepUnits = 1000 * positionScaleUnit
)

var (
	// ErrInvalidPosition reports a position string that cannot be represented
	// as a non-negative NUMERIC(20,10).
	ErrInvalidPosition = errors.New("hubclient: invalid board position")
	// ErrPositionExhausted reports that no exact position fits between the
	// requested neighbours; the caller must re-read the board (the Hub
	// rebalances on its next move) instead of guessing.
	ErrPositionExhausted = errors.New("hubclient: no room between board positions")

	bigScaleUnit = big.NewInt(positionScaleUnit)
	bigStepUnit  = big.NewInt(positionStepUnits)
	// Max magnitude of NUMERIC(20,10): 9999999999.9999999999 scaled units.
	bigMaxPosition = new(big.Int).Sub(new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil), big.NewInt(1))
)

// PositionBetween returns a position strictly between prev and next. An empty
// prev means "before every card" (the head); an empty next means "after every
// card" (the tail). It returns ErrPositionExhausted when the neighbours leave
// no representable slot and the board needs rebalancing.
func PositionBetween(prev, next string) (string, error) {
	lower, err := parsePosition(prev)
	if err != nil {
		return "", err
	}
	upper, err := parsePosition(next)
	if err != nil {
		return "", err
	}
	switch {
	case prev == "" && next == "":
		return formatPosition(bigStepUnit), nil
	case prev == "":
		// Head: midpoint between zero and the first card.
		return midpoint(big.NewInt(0), upper)
	case next == "":
		return after(lower)
	default:
		return midpoint(lower, upper)
	}
}

// PositionAfter returns the canonical append position after prev. An empty
// prev is the first card of an empty column.
func PositionAfter(prev string) (string, error) {
	lower, err := parsePosition(prev)
	if err != nil {
		return "", err
	}
	if prev == "" {
		return formatPosition(bigStepUnit), nil
	}
	return after(lower)
}

// ComparePositions orders two position strings numerically (-1, 0, +1). Empty
// positions sort first. An invalid position compares as equal to itself only;
// callers that need strictness should parse first.
func ComparePositions(a, b string) int {
	av, aerr := parsePosition(a)
	bv, berr := parsePosition(b)
	if aerr != nil || berr != nil {
		if aerr != nil && berr != nil {
			return 0
		}
		if aerr != nil {
			return -1
		}
		return 1
	}
	return av.Cmp(bv)
}

func midpoint(lower, upper *big.Int) (string, error) {
	if lower.Cmp(upper) >= 0 {
		return "", fmt.Errorf("%w: lower %s is not before upper %s", ErrPositionExhausted, formatPosition(lower), formatPosition(upper))
	}
	diff := new(big.Int).Sub(upper, lower)
	if diff.Cmp(big.NewInt(2)) < 0 {
		return "", fmt.Errorf("%w: no integer slot between %s and %s", ErrPositionExhausted, formatPosition(lower), formatPosition(upper))
	}
	half := new(big.Int).Quo(new(big.Int).Add(lower, upper), big.NewInt(2))
	return formatPosition(half), nil
}

func after(prev *big.Int) (string, error) {
	next := new(big.Int).Add(prev, bigStepUnit)
	if next.Cmp(bigMaxPosition) > 0 {
		return "", fmt.Errorf("%w: %s + step overflows NUMERIC(20,10)", ErrPositionExhausted, formatPosition(prev))
	}
	return formatPosition(next), nil
}

// parsePosition accepts the decimal strings the Hub emits ("1000.0000000000"),
// plain integers ("1000") and any decimal with at most 10 fractional digits.
// An empty string is the zero position (used for open ends).
func parsePosition(s string) (*big.Int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return big.NewInt(0), nil
	}
	rest := s
	if rest[0] == '+' {
		rest = rest[1:]
	}
	if rest == "" || rest[0] == '-' {
		return nil, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
	}
	intPart := rest
	fracPart := ""
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		intPart = rest[:dot]
		fracPart = rest[dot+1:]
		if fracPart == "" || strings.IndexByte(fracPart, '.') >= 0 {
			return nil, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
		}
	}
	if len(fracPart) > positionScale {
		return nil, fmt.Errorf("%w: more than %d fractional digits: %q", ErrInvalidPosition, positionScale, s)
	}
	if intPart == "" && fracPart == "" {
		return nil, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
	}
	digits := intPart + fracPart + strings.Repeat("0", positionScale-len(fracPart))
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return nil, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
		}
	}
	trimmed := strings.TrimLeft(digits, "0")
	if trimmed == "" {
		return big.NewInt(0), nil
	}
	v, ok := new(big.Int).SetString(trimmed, 10)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
	}
	if v.Cmp(bigMaxPosition) > 0 {
		return nil, fmt.Errorf("%w: %q exceeds NUMERIC(20,10)", ErrInvalidPosition, s)
	}
	return v, nil
}

// formatPosition renders scaled units the way the Hub does: always 10
// fractional digits, e.g. "1500.0000000000".
func formatPosition(v *big.Int) string {
	if v == nil || v.Sign() == 0 {
		return "0.0000000000"
	}
	whole, frac := new(big.Int).QuoRem(v, bigScaleUnit, new(big.Int))
	return fmt.Sprintf("%s.%010d", whole.String(), frac.Int64())
}
