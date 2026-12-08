package protocol

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

// MicrosPerUSD is the number of fixed-point micro-dollar units per $1.000000 USD.
const MicrosPerUSD int64 = 1_000_000

const (
	halfMicrosPerUSD = MicrosPerUSD / 2
	usdScale         = 6
)

var (
	ErrInvalidUSDAmount = errors.New("protocol: invalid USD amount")
	ErrUSDScaleExceeded = errors.New("protocol: USD amount exceeds 6 fractional decimal places")
	ErrUSDOverflow      = errors.New("protocol: USD amount overflows int64 micro-dollars")
	ErrInvalidPGNumeric = errors.New("protocol: invalid or non-finite pgtype.Numeric")
	bigTen              = big.NewInt(10)
	bigMicrosPerUSD     = big.NewInt(MicrosPerUSD)
	bigHalfMicrosPerUSD = big.NewInt(halfMicrosPerUSD)
	bigMaxInt64         = big.NewInt(math.MaxInt64)
	bigMinInt64Abs      = new(big.Int).Add(big.NewInt(math.MaxInt64), big.NewInt(1))
	maxInt64Magnitude   = uint64(math.MaxInt64)
	minInt64Magnitude   = uint64(math.MaxInt64) + 1
)

// USDAmount represents a fixed-point USD monetary value in micro-dollars (1e-6 USD).
// For example, 1_000_000 represents $1.000000 and 1 represents $0.000001.
type USDAmount int64

// ParseUSD strictly parses a decimal string with up to 6 fractional digits into USDAmount.
// It rejects empty strings, whitespace, NaN/Inf, scientific notation, more than 6 decimal
// places, and int64 overflow without ever using float64.
func ParseUSD(s string) (USDAmount, error) {
	if s == "" {
		return 0, fmt.Errorf("%w: empty string", ErrInvalidUSDAmount)
	}

	neg := false
	rest := s
	switch rest[0] {
	case '+':
		rest = rest[1:]
	case '-':
		neg = true
		rest = rest[1:]
	}
	if rest == "" {
		return 0, fmt.Errorf("%w: %q", ErrInvalidUSDAmount, s)
	}

	intPart := rest
	fracPart := ""
	hasDot := false
	if dotIdx := strings.IndexByte(rest, '.'); dotIdx >= 0 {
		hasDot = true
		intPart = rest[:dotIdx]
		fracPart = rest[dotIdx+1:]
		if strings.IndexByte(fracPart, '.') >= 0 {
			return 0, fmt.Errorf("%w: multiple decimal points in %q", ErrInvalidUSDAmount, s)
		}
		if fracPart == "" {
			return 0, fmt.Errorf("%w: trailing decimal point in %q", ErrInvalidUSDAmount, s)
		}
	}

	if intPart == "" && !hasDot {
		return 0, fmt.Errorf("%w: %q", ErrInvalidUSDAmount, s)
	}
	if len(fracPart) > usdScale {
		return 0, fmt.Errorf("%w: %q", ErrUSDScaleExceeded, s)
	}

	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, fmt.Errorf("%w: unexpected character in %q", ErrInvalidUSDAmount, s)
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, fmt.Errorf("%w: unexpected character in %q", ErrInvalidUSDAmount, s)
		}
	}

	limit := maxInt64Magnitude
	if neg {
		limit = minInt64Magnitude
	}

	var wholeMag uint64
	for i := 0; i < len(intPart); i++ {
		d := uint64(intPart[i] - '0')
		if wholeMag > (limit-d)/10 {
			return 0, fmt.Errorf("%w: %q", ErrUSDOverflow, s)
		}
		wholeMag = wholeMag*10 + d
	}

	if wholeMag > limit/uint64(MicrosPerUSD) {
		return 0, fmt.Errorf("%w: %q", ErrUSDOverflow, s)
	}
	totalMag := wholeMag * uint64(MicrosPerUSD)

	var fracMag uint64
	for i := 0; i < usdScale; i++ {
		var d uint64
		if i < len(fracPart) {
			d = uint64(fracPart[i] - '0')
		}
		fracMag = fracMag*10 + d
	}

	if totalMag > limit-fracMag {
		return 0, fmt.Errorf("%w: %q", ErrUSDOverflow, s)
	}
	totalMag += fracMag

	if neg {
		if totalMag == 0 {
			return 0, nil
		}
		if totalMag == minInt64Magnitude {
			return USDAmount(math.MinInt64), nil
		}
		return -USDAmount(totalMag), nil
	}
	return USDAmount(totalMag), nil
}

// String formats USDAmount with an exact 6-decimal-place representation (e.g. "0.000001", "-1.250000").
func (a USDAmount) String() string {
	var mag uint64
	sign := ""
	if a < 0 {
		sign = "-"
		mag = uint64(-(a + 1)) + 1
	} else {
		mag = uint64(a)
	}
	whole := mag / uint64(MicrosPerUSD)
	frac := mag % uint64(MicrosPerUSD)
	return fmt.Sprintf("%s%d.%06d", sign, whole, frac)
}

// MarshalText encodes USDAmount as a 6-decimal-place string for JSON/text serialization.
func (a USDAmount) MarshalText() ([]byte, error) {
	return []byte(a.String()), nil
}

// UnmarshalText decodes a strict decimal string into USDAmount.
func (a *USDAmount) UnmarshalText(text []byte) error {
	parsed, err := ParseUSD(string(text))
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}

// Add returns CheckedAdd(a, b).
func (a USDAmount) Add(b USDAmount) (USDAmount, error) {
	return CheckedAdd(a, b)
}

// Sub returns CheckedSub(a, b).
func (a USDAmount) Sub(b USDAmount) (USDAmount, error) {
	return CheckedSub(a, b)
}

// CheckedAdd adds two USDAmount values and returns ErrUSDOverflow on int64 overflow.
func CheckedAdd(a, b USDAmount) (USDAmount, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, fmt.Errorf("%w: %s + %s", ErrUSDOverflow, a.String(), b.String())
	}
	return a + b, nil
}

// CheckedSub subtracts b from a and returns ErrUSDOverflow on int64 overflow.
func CheckedSub(a, b USDAmount) (USDAmount, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, fmt.Errorf("%w: %s - %s", ErrUSDOverflow, a.String(), b.String())
	}
	return a - b, nil
}

// MulTokens computes tokens * pricePer1M / 1_000_000 using arbitrary-precision integers
// with half-up rounding (half away from zero) and zero float64 conversion.
func MulTokens(tokens int64, pricePer1M USDAmount) (USDAmount, error) {
	if tokens == 0 || pricePer1M == 0 {
		return 0, nil
	}

	prod := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(int64(pricePer1M)))
	neg := prod.Sign() < 0
	if neg {
		prod.Neg(prod)
	}

	prod.Add(prod, bigHalfMicrosPerUSD)
	prod.Quo(prod, bigMicrosPerUSD)

	if neg {
		if prod.Cmp(bigMinInt64Abs) > 0 {
			return 0, fmt.Errorf("%w: MulTokens(%d, %s)", ErrUSDOverflow, tokens, pricePer1M.String())
		}
		if prod.Cmp(bigMinInt64Abs) == 0 {
			return USDAmount(math.MinInt64), nil
		}
		prod.Neg(prod)
		return USDAmount(prod.Int64()), nil
	}

	if prod.Cmp(bigMaxInt64) > 0 {
		return 0, fmt.Errorf("%w: MulTokens(%d, %s)", ErrUSDOverflow, tokens, pricePer1M.String())
	}
	return USDAmount(prod.Int64()), nil
}

// ToPGNumeric converts USDAmount to an exact pgtype.Numeric with Exp = -6.
func (a USDAmount) ToPGNumeric() pgtype.Numeric {
	return pgtype.Numeric{
		Int:   big.NewInt(int64(a)),
		Exp:   -usdScale,
		Valid: true,
	}
}

// FromPGNumeric converts a pgtype.Numeric to USDAmount by scaling Exp to -6 using
// exact integer/decimal arithmetic without float64.
func FromPGNumeric(n pgtype.Numeric) (USDAmount, error) {
	if !n.Valid || n.NaN || n.InfinityModifier != pgtype.Finite {
		return 0, ErrInvalidPGNumeric
	}
	if n.Int == nil || n.Int.Sign() == 0 {
		return 0, nil
	}

	expDiff := int64(n.Exp) + usdScale
	val := new(big.Int).Set(n.Int)

	switch {
	case expDiff == 0:
		if !val.IsInt64() {
			return 0, fmt.Errorf("%w: numeric value out of int64 range", ErrUSDOverflow)
		}
		return USDAmount(val.Int64()), nil

	case expDiff > 0:
		// Any non-zero integer multiplied by 10^20+ exceeds int64 bounds.
		if expDiff > 20 {
			return 0, fmt.Errorf("%w: numeric exponent %d overflows int64", ErrUSDOverflow, n.Exp)
		}
		scale := new(big.Int).Exp(bigTen, big.NewInt(expDiff), nil)
		val.Mul(val, scale)
		if !val.IsInt64() {
			return 0, fmt.Errorf("%w: scaled numeric overflows int64", ErrUSDOverflow)
		}
		return USDAmount(val.Int64()), nil

	default:
		shift := -expDiff
		// Guard against huge negative exponents causing large big.Int allocations.
		absDigits := val.String()
		if absDigits[0] == '-' {
			absDigits = absDigits[1:]
		}
		if shift >= int64(len(absDigits)) {
			return 0, fmt.Errorf("%w: numeric exponent %d has >6 fractional digits", ErrUSDScaleExceeded, n.Exp)
		}
		scale := new(big.Int).Exp(bigTen, big.NewInt(shift), nil)
		quo, rem := new(big.Int).QuoRem(val, scale, new(big.Int))
		if rem.Sign() != 0 {
			return 0, fmt.Errorf("%w: numeric has non-zero digits beyond 6 decimal places", ErrUSDScaleExceeded)
		}
		if !quo.IsInt64() {
			return 0, fmt.Errorf("%w: scaled numeric overflows int64", ErrUSDOverflow)
		}
		return USDAmount(quo.Int64()), nil
	}
}
