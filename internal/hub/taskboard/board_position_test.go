package taskboard

import (
	"errors"
	"math/big"
	"testing"

	"connectrpc.com/connect"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/jackc/pgx/v5/pgtype"
)

func mustPosition(t *testing.T, s string) Position {
	t.Helper()
	p, err := ParsePosition(s)
	if err != nil {
		t.Fatalf("parse position %q: %v", s, err)
	}
	return p
}

func TestParsePositionAndString(t *testing.T) {
	valid := map[string]string{
		"0":                     "0.0000000000",
		"1000":                  "1000.0000000000",
		"0.0000000001":          "0.0000000001",
		"+1.5":                  "1.5000000000",
		".5":                    "0.5000000000",
		"0001.25":               "1.2500000000",
		"9999999999.9999999999": "9999999999.9999999999",
	}
	for in, want := range valid {
		p := mustPosition(t, in)
		if got := p.String(); got != want {
			t.Fatalf("parse %q = %q, want %q", in, got, want)
		}
	}

	invalid := []string{
		"", " 1", "1 ", "-1", "1.", ".", "1.2.3", "1e3", "0x10",
		"1.12345678901", "abc", "+", "+.",
	}
	for _, in := range invalid {
		if _, err := ParsePosition(in); !errors.Is(err, ErrInvalidPosition) {
			t.Fatalf("parse %q error = %v, want ErrInvalidPosition", in, err)
		}
	}
	if _, err := ParsePosition("10000000000"); !errors.Is(err, ErrPositionOverflow) {
		t.Fatalf("overflow error = %v, want ErrPositionOverflow", err)
	}
}

func TestPositionFromUnitsAndSlot(t *testing.T) {
	if _, err := PositionFromUnits(nil); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("nil units error = %v", err)
	}
	if _, err := PositionFromUnits(big.NewInt(-1)); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("negative units error = %v", err)
	}
	if _, err := PositionFromUnits(new(big.Int).Add(bigMaxPositionUnits, big.NewInt(1))); !errors.Is(err, ErrPositionOverflow) {
		t.Fatalf("overflow units error = %v", err)
	}
	p, err := PositionFromUnits(big.NewInt(1))
	if err != nil || p.String() != "0.0000000001" {
		t.Fatalf("one unit = %v, %v", p.String(), err)
	}

	for slot, want := range map[int]string{0: "1000.0000000000", 1: "2000.0000000000", 5: "6000.0000000000"} {
		got, err := PositionFromSlot(slot)
		if err != nil {
			t.Fatalf("slot %d: %v", slot, err)
		}
		if got.String() != want {
			t.Fatalf("slot %d = %s, want %s", slot, got.String(), want)
		}
	}
	if _, err := PositionFromSlot(-1); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("negative slot error = %v", err)
	}
}

func TestPositionAddStepAndOverflow(t *testing.T) {
	p := mustPosition(t, "1000")
	next, ok := p.AddStep()
	if !ok || next.String() != "2000.0000000000" {
		t.Fatalf("AddStep = %s, %v", next.String(), ok)
	}
	if p.String() != "1000.0000000000" {
		t.Fatal("AddStep mutated receiver")
	}

	max, err := PositionFromUnits(new(big.Int).Set(bigMaxPositionUnits))
	if err != nil {
		t.Fatalf("max position: %v", err)
	}
	if _, ok := max.AddStep(); ok {
		t.Fatal("AddStep at max should report overflow")
	}

	zero := Position{}
	if !zero.IsZero() || mustPosition(t, "0").IsZero() != true {
		t.Fatal("zero detection failed")
	}
	if mustPosition(t, "0.0000000001").IsZero() {
		t.Fatal("non-zero position reported zero")
	}
	if DefaultPositionStep.String() != "1000.0000000000" {
		t.Fatalf("default step = %s", DefaultPositionStep.String())
	}
}

func TestComputeMidpoint(t *testing.T) {
	lower := mustPosition(t, "1000")
	upper := mustPosition(t, "3000")
	mid, ok := ComputeMidpoint(lower, upper)
	if !ok || mid.String() != "2000.0000000000" {
		t.Fatalf("midpoint = %s, %v", mid.String(), ok)
	}
	if mid.Cmp(lower) <= 0 || mid.Cmp(upper) >= 0 {
		t.Fatal("midpoint outside bounds")
	}

	fromZero, ok := ComputeMidpoint(mustPosition(t, "0"), lower)
	if !ok || fromZero.String() != "500.0000000000" {
		t.Fatalf("zero midpoint = %s, %v", fromZero.String(), ok)
	}

	oneUnit, _ := PositionFromUnits(big.NewInt(1))
	twoUnits, _ := PositionFromUnits(big.NewInt(2))
	if _, ok := ComputeMidpoint(oneUnit, twoUnits); ok {
		t.Fatal("adjacent units have no representable midpoint")
	}
	if _, ok := ComputeMidpoint(upper, lower); ok {
		t.Fatal("inverted bounds must fail")
	}
	if _, ok := ComputeMidpoint(lower, lower); ok {
		t.Fatal("equal bounds must fail")
	}
}

func TestComputeMidpointZeroValue(t *testing.T) {
	// The zero Position has nil units; helpers must treat it as "0" instead of panicking.
	upper := mustPosition(t, "1000")
	mid, ok := ComputeMidpoint(Position{}, upper)
	if !ok || mid.String() != "500.0000000000" {
		t.Fatalf("midpoint from zero value = %s, %v", mid.String(), ok)
	}
	if mid.Cmp(Position{}) <= 0 || mid.Cmp(upper) >= 0 {
		t.Fatal("midpoint from zero value outside bounds")
	}

	// Zero upper is the lowest position, so a positive lower is inverted.
	if _, ok := ComputeMidpoint(upper, Position{}); ok {
		t.Fatal("inverted bounds with zero upper must fail")
	}
	// Equal zero positions have no strict midpoint and must not panic.
	if _, ok := ComputeMidpoint(Position{}, Position{}); ok {
		t.Fatal("equal zero positions must fail")
	}
	// Explicit and zero-value representations of "0" compare equal.
	zero := Position{}
	if zero.Cmp(mustPosition(t, "0")) != 0 || mustPosition(t, "0").Cmp(zero) != 0 {
		t.Fatal("zero value and parsed zero must compare equal")
	}
	if zero.String() != "0.0000000000" {
		t.Fatalf("zero value string = %s", zero.String())
	}
}

func TestComputeMidpointRounding(t *testing.T) {
	// Odd unit sum truncates toward the lower bound (floor) but stays strictly between.
	lower, _ := PositionFromUnits(big.NewInt(1))
	upper, _ := PositionFromUnits(big.NewInt(4))
	mid, ok := ComputeMidpoint(lower, upper)
	if !ok || mid.String() != "0.0000000002" {
		t.Fatalf("rounding midpoint = %s, %v", mid.String(), ok)
	}
	if mid.Cmp(lower) <= 0 || mid.Cmp(upper) >= 0 {
		t.Fatal("rounded midpoint outside bounds")
	}

	// Even unit sums land exactly in the middle.
	evenLower, _ := PositionFromUnits(big.NewInt(2))
	evenUpper, _ := PositionFromUnits(big.NewInt(6))
	evenMid, ok := ComputeMidpoint(evenLower, evenUpper)
	if !ok || evenMid.String() != "0.0000000004" {
		t.Fatalf("even midpoint = %s, %v", evenMid.String(), ok)
	}
}

func TestAppendPositionFromZero(t *testing.T) {
	// Appending to an empty column starts from the zero value.
	next, ok := Position{}.AddStep()
	if !ok || next.String() != "1000.0000000000" {
		t.Fatalf("append from zero value = %s, %v", next.String(), ok)
	}

	inserted, rebalancedExisting, rebalanced, err := ComputeInsertBetween(nil, -1)
	if err != nil || rebalanced || len(rebalancedExisting) != 0 || inserted.String() != "1000.0000000000" {
		t.Fatalf("append into empty = %s, %v, %v, %v", inserted.String(), rebalancedExisting, rebalanced, err)
	}

	existing := []Position{mustPosition(t, "1000"), mustPosition(t, "2000")}
	appended, _, rebalanced, err := ComputeInsertBetween(existing, len(existing)-1)
	if err != nil || rebalanced || appended.String() != "3000.0000000000" {
		t.Fatalf("append after last = %s, %v, %v", appended.String(), rebalanced, err)
	}
}

func TestRebalancePositionsOrdering(t *testing.T) {
	positions, err := RebalancePositions(4)
	if err != nil {
		t.Fatalf("rebalance: %v", err)
	}
	want := []string{"1000.0000000000", "2000.0000000000", "3000.0000000000", "4000.0000000000"}
	for i := range positions {
		if positions[i].String() != want[i] {
			t.Fatalf("positions[%d] = %s, want %s", i, positions[i].String(), want[i])
		}
		if i > 0 && positions[i-1].Cmp(positions[i]) >= 0 {
			t.Fatalf("positions not strictly ordered at %d", i)
		}
	}
	if got, err := RebalancePositions(0); err != nil || len(got) != 0 {
		t.Fatalf("empty rebalance = %v, %v", got, err)
	}
}

func TestComputeInsertBetween(t *testing.T) {
	existing := []Position{
		mustPosition(t, "1000"),
		mustPosition(t, "2000"),
		mustPosition(t, "3000"),
	}

	first, updates, rebalanced, err := ComputeInsertBetween(existing, -1)
	if err != nil || rebalanced || len(updates) != 0 || first.String() != "500.0000000000" {
		t.Fatalf("insert before first = %s, %v, %v, %v", first.String(), updates, rebalanced, err)
	}
	middle, _, rebalanced, err := ComputeInsertBetween(existing, 0)
	if err != nil || rebalanced || middle.String() != "1500.0000000000" {
		t.Fatalf("insert middle = %s, %v, %v", middle.String(), rebalanced, err)
	}
	last, _, rebalanced, err := ComputeInsertBetween(existing, len(existing)-1)
	if err != nil || rebalanced || last.String() != "4000.0000000000" {
		t.Fatalf("append = %s, %v, %v", last.String(), rebalanced, err)
	}

	empty, updates, rebalanced, err := ComputeInsertBetween(nil, 0)
	if err == nil {
		t.Fatalf("empty list with afterIdx 0 should be out of range, got %s %v %v", empty.String(), updates, rebalanced)
	}
	empty, _, rebalanced, err = ComputeInsertBetween(nil, -1)
	if err != nil || rebalanced || empty.String() != "1000.0000000000" {
		t.Fatalf("insert into empty = %s, %v, %v", empty.String(), rebalanced, err)
	}

	// Exhausted precision forces canonical rebalancing, preserving order.
	tight := []Position{
		func() Position { p, _ := PositionFromUnits(big.NewInt(1)); return p }(),
		func() Position { p, _ := PositionFromUnits(big.NewInt(2)); return p }(),
	}
	inserted, rebalancedExisting, rebalanced, err := ComputeInsertBetween(tight, 0)
	if err != nil || !rebalanced {
		t.Fatalf("tight insert = %s, %v, %v", inserted.String(), rebalanced, err)
	}
	if inserted.String() != "2000.0000000000" {
		t.Fatalf("rebalanced inserted = %s", inserted.String())
	}
	if len(rebalancedExisting) != 2 ||
		rebalancedExisting[0].String() != "1000.0000000000" ||
		rebalancedExisting[1].String() != "3000.0000000000" {
		t.Fatalf("rebalanced existing = %v", rebalancedExisting)
	}
	for i := 1; i < len(rebalancedExisting); i++ {
		if rebalancedExisting[i-1].Cmp(rebalancedExisting[i]) >= 0 {
			t.Fatal("rebalanced existing order broken")
		}
	}
	if rebalancedExisting[0].Cmp(inserted) >= 0 || inserted.Cmp(rebalancedExisting[1]) >= 0 {
		t.Fatal("inserted position not between neighbours")
	}

	if _, _, _, err := ComputeInsertBetween(existing, -2); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("negative afterIdx error = %v", err)
	}
	if _, _, _, err := ComputeInsertBetween(existing, len(existing)); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("past-end afterIdx error = %v", err)
	}
}

func TestComputeMovePosition(t *testing.T) {
	taskA, taskB := connectx.NewUUIDv7(), connectx.NewUUIDv7()
	existing := []columnTaskPos{
		{TaskID: taskA, Position: mustPosition(t, "1000")},
		{TaskID: taskB, Position: mustPosition(t, "2000")},
	}

	appended, updates, rebalanced, err := computeMovePosition(existing, "")
	if err != nil || rebalanced || len(updates) != 0 || appended.String() != "3000.0000000000" {
		t.Fatalf("append = %s, %v, %v, %v", appended.String(), updates, rebalanced, err)
	}

	empty, _, _, err := computeMovePosition(nil, "")
	if err != nil || empty.String() != "1000.0000000000" {
		t.Fatalf("empty append = %s, %v", empty.String(), err)
	}

	free, updates, rebalanced, err := computeMovePosition(existing, "1500")
	if err != nil || rebalanced || len(updates) != 0 || free.String() != "1500.0000000000" {
		t.Fatalf("free position = %s, %v, %v, %v", free.String(), updates, rebalanced, err)
	}

	before, _, _, err := computeMovePosition(existing, "1000")
	if err != nil || before.String() != "500.0000000000" {
		t.Fatalf("collision before = %s, %v", before.String(), err)
	}
	between, _, _, err := computeMovePosition(existing, "2000")
	if err != nil || between.String() != "1500.0000000000" {
		t.Fatalf("collision between = %s, %v", between.String(), err)
	}

	if _, _, _, err := computeMovePosition(existing, "0"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("zero position error = %v, want InvalidArgument", err)
	}
	if _, _, _, err := computeMovePosition(existing, "bogus"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid position error = %v, want InvalidArgument", err)
	}

	tight := []columnTaskPos{
		{TaskID: taskA, Position: func() Position { p, _ := PositionFromUnits(big.NewInt(1)); return p }()},
		{TaskID: taskB, Position: func() Position { p, _ := PositionFromUnits(big.NewInt(2)); return p }()},
	}
	moved, updates, rebalanced, err := computeMovePosition(tight, "0.0000000002")
	if err != nil || !rebalanced || len(updates) != 2 {
		t.Fatalf("tight collision = %s, %v, %v, %v", moved.String(), updates, rebalanced, err)
	}
	if moved.String() != "2000.0000000000" {
		t.Fatalf("tight moved = %s", moved.String())
	}
	if updates[0].Position.String() != "1000.0000000000" || updates[1].Position.String() != "3000.0000000000" {
		t.Fatalf("tight updates = %v", updates)
	}

	max, err := PositionFromUnits(new(big.Int).Set(bigMaxPositionUnits))
	if err != nil {
		t.Fatalf("max: %v", err)
	}
	overflow, updates, rebalanced, err := computeMovePosition([]columnTaskPos{{TaskID: taskA, Position: max}}, "")
	if err != nil || !rebalanced || len(updates) != 1 {
		t.Fatalf("overflow append = %s, %v, %v, %v", overflow.String(), updates, rebalanced, err)
	}
	if overflow.String() != "2000.0000000000" || updates[0].Position.String() != "1000.0000000000" {
		t.Fatalf("overflow result = %s, updates %v", overflow.String(), updates)
	}
}

func TestPositionPGNumericRoundTrip(t *testing.T) {
	for _, raw := range []string{"0", "0.0000000001", "1234.5678901234", "9999999999.9999999999"} {
		p := mustPosition(t, raw)
		n := p.ToPGNumeric()
		if !n.Valid || n.Exp != -positionScale {
			t.Fatalf("%s: unexpected numeric %+v", raw, n)
		}
		back, err := PositionFromPGNumeric(n)
		if err != nil {
			t.Fatalf("%s: from numeric: %v", raw, err)
		}
		if back.Cmp(p) != 0 {
			t.Fatalf("%s: round trip = %s", raw, back.String())
		}
	}

	if _, err := PositionFromPGNumeric(pgtype.Numeric{Valid: false}); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("invalid numeric error = %v", err)
	}
	if _, err := PositionFromPGNumeric(pgtype.Numeric{Valid: true, NaN: true}); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("NaN numeric error = %v", err)
	}
	if _, err := PositionFromPGNumeric(pgtype.Numeric{Valid: true, Int: big.NewInt(-1), Exp: -10}); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("negative numeric error = %v", err)
	}
	// 15.0000000000 stored as 15 with Exp 0 needs a positive exponent shift.
	shifted, err := PositionFromPGNumeric(pgtype.Numeric{Valid: true, Int: big.NewInt(15), Exp: 0})
	if err != nil || shifted.String() != "15.0000000000" {
		t.Fatalf("positive exponent = %s, %v", shifted.String(), err)
	}
	// More precision than 10 decimal places cannot be represented exactly.
	if _, err := PositionFromPGNumeric(pgtype.Numeric{Valid: true, Int: big.NewInt(123), Exp: -12}); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("excess precision error = %v", err)
	}
}
