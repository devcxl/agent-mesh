package orchestrator

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	positionScale      = 10
	positionStepWhole  = 1000
	positionScaleUnits = 10_000_000_000 // 10^10
)

var (
	ErrInvalidPosition  = errors.New("orchestrator: invalid NUMERIC(20,10) position")
	ErrPositionOverflow = errors.New("orchestrator: position exceeds NUMERIC(20,10) precision")

	bigPositionTen       = big.NewInt(10)
	bigPositionScaleUnit = big.NewInt(positionScaleUnits)
	// Max magnitude for NUMERIC(20,10) is 10^20 - 1 scaled units (9999999999.9999999999).
	bigMaxPositionUnits = new(big.Int).Sub(new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil), big.NewInt(1))
	// Default append step: 1000.0000000000
	DefaultPositionStep = Position{units: big.NewInt(positionStepWhole * positionScaleUnits)}
)

// Position represents an exact fixed-point NUMERIC(20,10) board ordering value
// scaled by 10^10 (1 unit = 0.0000000001). Zero float64 is ever used.
type Position struct {
	units *big.Int
}

func newPosition(units *big.Int) Position {
	if units == nil {
		return Position{units: big.NewInt(0)}
	}
	return Position{units: new(big.Int).Set(units)}
}

// PositionFromUnits constructs a Position from scaled 10^-10 integer units.
func PositionFromUnits(units *big.Int) (Position, error) {
	if units == nil {
		return Position{}, fmt.Errorf("%w: nil units", ErrInvalidPosition)
	}
	if units.Sign() < 0 {
		return Position{}, fmt.Errorf("%w: negative position", ErrInvalidPosition)
	}
	if units.Cmp(bigMaxPositionUnits) > 0 {
		return Position{}, ErrPositionOverflow
	}
	return newPosition(units), nil
}

// PositionFromSlot returns the canonical 1-based rebalance position: (slot + 1) * 1000.
func PositionFromSlot(slot int) (Position, error) {
	if slot < 0 {
		return Position{}, fmt.Errorf("%w: negative slot %d", ErrInvalidPosition, slot)
	}
	units := new(big.Int).Mul(big.NewInt(int64(slot+1)*positionStepWhole), bigPositionScaleUnit)
	return PositionFromUnits(units)
}

// ParsePosition strictly parses a decimal string into a non-negative NUMERIC(20,10) Position.
func ParsePosition(s string) (Position, error) {
	if s == "" || strings.TrimSpace(s) != s {
		return Position{}, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
	}

	rest := s
	if rest[0] == '+' {
		rest = rest[1:]
	} else if rest[0] == '-' {
		return Position{}, fmt.Errorf("%w: negative position %q", ErrInvalidPosition, s)
	}
	if rest == "" {
		return Position{}, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
	}

	intPart := rest
	fracPart := ""
	hasDot := false
	if dotIdx := strings.IndexByte(rest, '.'); dotIdx >= 0 {
		hasDot = true
		intPart = rest[:dotIdx]
		fracPart = rest[dotIdx+1:]
		if strings.IndexByte(fracPart, '.') >= 0 || fracPart == "" {
			return Position{}, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
		}
	}
	if intPart == "" && !hasDot {
		return Position{}, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
	}
	if len(fracPart) > positionScale {
		return Position{}, fmt.Errorf("%w: exceeds 10 fractional decimal places: %q", ErrInvalidPosition, s)
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return Position{}, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return Position{}, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
		}
	}

	whole := new(big.Int)
	if intPart != "" {
		if _, ok := whole.SetString(intPart, 10); !ok {
			return Position{}, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
		}
	}
	paddedFrac := fracPart + strings.Repeat("0", positionScale-len(fracPart))
	frac := new(big.Int)
	if _, ok := frac.SetString(paddedFrac, 10); !ok {
		return Position{}, fmt.Errorf("%w: %q", ErrInvalidPosition, s)
	}

	units := new(big.Int).Mul(whole, bigPositionScaleUnit)
	units.Add(units, frac)
	if units.Cmp(bigMaxPositionUnits) > 0 {
		return Position{}, ErrPositionOverflow
	}
	return Position{units: units}, nil
}

// unitsOrZero returns the scaled units of p, treating the zero value as "0".
// The returned pointer aliases p.units when non-nil and must not be mutated.
func (p Position) unitsOrZero() *big.Int {
	if p.units == nil {
		return big.NewInt(0)
	}
	return p.units
}

// String formats Position with exact 10 fractional decimal places matching NUMERIC(20,10).
func (p Position) String() string {
	whole, frac := new(big.Int).QuoRem(p.unitsOrZero(), bigPositionScaleUnit, new(big.Int))
	return fmt.Sprintf("%s.%010d", whole.String(), frac.Int64())
}

// Cmp compares two Positions (-1, 0, +1).
func (p Position) Cmp(other Position) int {
	return p.unitsOrZero().Cmp(other.unitsOrZero())
}

// IsZero reports whether p == 0.
func (p Position) IsZero() bool {
	return p.units == nil || p.units.Sign() == 0
}

// AddStep adds 1000.0000000000 to p. Returns false if it would overflow NUMERIC(20,10).
func (p Position) AddStep() (Position, bool) {
	next := new(big.Int).Add(p.unitsOrZero(), big.NewInt(positionStepWhole*positionScaleUnits))
	if next.Cmp(bigMaxPositionUnits) > 0 {
		return Position{}, false
	}
	return Position{units: next}, true
}

// ToPGNumeric converts Position to an exact pgtype.Numeric with Exp = -10.
func (p Position) ToPGNumeric() pgtype.Numeric {
	return pgtype.Numeric{
		Int:   new(big.Int).Set(p.unitsOrZero()),
		Exp:   -positionScale,
		Valid: true,
	}
}

// PositionFromPGNumeric converts a pgtype.Numeric to Position without float64.
func PositionFromPGNumeric(n pgtype.Numeric) (Position, error) {
	if !n.Valid || n.NaN || n.InfinityModifier != pgtype.Finite {
		return Position{}, ErrInvalidPosition
	}
	if n.Int == nil || n.Int.Sign() == 0 {
		return Position{units: big.NewInt(0)}, nil
	}
	if n.Int.Sign() < 0 {
		return Position{}, fmt.Errorf("%w: negative numeric position", ErrInvalidPosition)
	}

	expDiff := int64(n.Exp) + positionScale
	val := new(big.Int).Set(n.Int)
	switch {
	case expDiff == 0:
	case expDiff > 0:
		if expDiff > 25 {
			return Position{}, ErrPositionOverflow
		}
		scale := new(big.Int).Exp(bigPositionTen, big.NewInt(expDiff), nil)
		val.Mul(val, scale)
	default:
		shift := -expDiff
		if shift > 30 {
			return Position{}, fmt.Errorf("%w: exponent %d exceeds scale", ErrInvalidPosition, n.Exp)
		}
		scale := new(big.Int).Exp(bigPositionTen, big.NewInt(shift), nil)
		quo, rem := new(big.Int).QuoRem(val, scale, new(big.Int))
		if rem.Sign() != 0 {
			return Position{}, fmt.Errorf("%w: non-zero digits beyond 10 decimal places", ErrInvalidPosition)
		}
		val = quo
	}
	if val.Cmp(bigMaxPositionUnits) > 0 {
		return Position{}, ErrPositionOverflow
	}
	return Position{units: val}, nil
}

// ComputeMidpoint computes the exact midpoint strictly between lower and upper (lower < upper)
// in NUMERIC(20,10) space. If no representable value exists strictly between lower and upper
// (i.e. upper - lower <= 1 scaled unit), ok is false and callers must rebalance the column.
func ComputeMidpoint(lower, upper Position) (mid Position, ok bool) {
	lo, hi := lower.unitsOrZero(), upper.unitsOrZero()
	if lo.Cmp(hi) >= 0 {
		return Position{}, false
	}
	diff := new(big.Int).Sub(hi, lo)
	if diff.Cmp(big.NewInt(1)) <= 0 {
		return Position{}, false
	}
	sum := new(big.Int).Add(lo, hi)
	half := new(big.Int).Quo(sum, big.NewInt(2))
	if half.Cmp(lo) <= 0 || half.Cmp(hi) >= 0 {
		return Position{}, false
	}
	return Position{units: half}, true
}

// RebalancePositions assigns canonical 1000, 2000, ... positions for count items.
func RebalancePositions(count int) ([]Position, error) {
	out := make([]Position, count)
	for i := 0; i < count; i++ {
		p, err := PositionFromSlot(i)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}
