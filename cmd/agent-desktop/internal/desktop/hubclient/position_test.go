package hubclient

import (
	"errors"
	"testing"
)

func TestPositionBetween(t *testing.T) {
	cases := []struct {
		name       string
		prev, next string
		want       string
	}{
		{"empty column", "", "", "1000.0000000000"},
		{"head", "", "1000", "500.0000000000"},
		{"tail", "1000", "", "2000.0000000000"},
		{"middle", "1000", "2000", "1500.0000000000"},
		{"tight", "1000.0000000000", "1000.0000000002", "1000.0000000001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PositionBetween(tc.prev, tc.next)
			if err != nil {
				t.Fatalf("PositionBetween(%q, %q): %v", tc.prev, tc.next, err)
			}
			if got != tc.want {
				t.Fatalf("PositionBetween(%q, %q) = %q, want %q", tc.prev, tc.next, got, tc.want)
			}
		})
	}
}

func TestPositionBetweenExhausted(t *testing.T) {
	if _, err := PositionBetween("1000.0000000000", "1000.0000000001"); !errors.Is(err, ErrPositionExhausted) {
		t.Fatalf("expected ErrPositionExhausted, got %v", err)
	}
	if _, err := PositionBetween("1000", "900"); !errors.Is(err, ErrPositionExhausted) {
		t.Fatalf("expected ErrPositionExhausted for reversed neighbours, got %v", err)
	}
	if _, err := PositionAfter("9999999999.0000000000"); !errors.Is(err, ErrPositionExhausted) {
		t.Fatalf("expected overflow, got %v", err)
	}
}

func TestPositionParseAndCompare(t *testing.T) {
	if _, err := PositionAfter("1.12345678901"); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("expected ErrInvalidPosition for >10 dp, got %v", err)
	}
	if _, err := PositionAfter("-1"); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("expected ErrInvalidPosition for negative, got %v", err)
	}
	if _, err := PositionAfter("abc"); !errors.Is(err, ErrInvalidPosition) {
		t.Fatalf("expected ErrInvalidPosition for non-numeric, got %v", err)
	}
	if got, err := PositionAfter(""); err != nil || got != "1000.0000000000" {
		t.Fatalf("PositionAfter(empty) = %q, %v", got, err)
	}
	if ComparePositions("500", "1000") >= 0 {
		t.Fatal("500 should sort before 1000")
	}
	if ComparePositions("1000.5000000000", "1000.5") != 0 {
		t.Fatal("equivalent decimal forms should compare equal")
	}
	if ComparePositions("", "0.0000000001") >= 0 {
		t.Fatal("empty position should sort first")
	}
}
