package theme

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"":         System,
		"system":   System,
		"light":    Light,
		"dark":     Dark,
		"nonsense": System,
	}
	for input, want := range cases {
		if got := Normalize(input); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestDarkFor(t *testing.T) {
	cases := []struct {
		preference string
		systemDark bool
		want       bool
	}{
		{Light, true, false},
		{Dark, false, true},
		{System, true, true},
		{System, false, false},
		{"", true, true},
	}
	for _, c := range cases {
		if got := DarkFor(c.preference, c.systemDark); got != c.want {
			t.Errorf("DarkFor(%q, %v) = %v, want %v", c.preference, c.systemDark, got, c.want)
		}
	}
}

func TestFlightThemeTokens(t *testing.T) {
	light := FlightTheme(false)
	if light.Dark {
		t.Fatal("light theme marked dark")
	}
	if light.Background != ui.Hex("#EEF1F4") || light.Surface != ui.Hex("#FFFFFF") {
		t.Fatalf("light background/surface = %v/%v", light.Background, light.Surface)
	}
	if light.Accent != ui.Hex("#2453D6") || light.Text != ui.Hex("#101820") {
		t.Fatalf("light accent/text = %v/%v", light.Accent, light.Text)
	}
	if light.Radius != 8 || light.Spacing != 4 {
		t.Fatalf("light radius/spacing = %v/%v", light.Radius, light.Spacing)
	}
	if light.FontSize <= 0 {
		t.Fatal("light theme must keep a system font size")
	}

	dark := FlightTheme(true)
	if !dark.Dark {
		t.Fatal("dark theme not marked dark")
	}
	if dark.Background != ui.Hex("#0D1117") || dark.Surface != ui.Hex("#151B23") {
		t.Fatalf("dark background/surface = %v/%v", dark.Background, dark.Surface)
	}
	if dark.Accent != ui.Hex("#7C9DFF") || dark.AccentText != ui.Hex("#0B1020") {
		t.Fatalf("dark accent/accent text = %v/%v", dark.Accent, dark.AccentText)
	}
	if dark.Radius != 8 || dark.Spacing != 4 {
		t.Fatalf("dark radius/spacing = %v/%v", dark.Radius, dark.Spacing)
	}
}

func TestFlightThemeKeepsContrastRoles(t *testing.T) {
	for _, dark := range []bool{false, true} {
		theme := FlightTheme(dark)
		if theme.Danger == theme.Success || theme.Danger == theme.Warning {
			t.Fatalf("dark=%v: status colors must stay distinct", dark)
		}
		if theme.SurfaceHover == theme.Surface {
			t.Fatalf("dark=%v: hover surface must differ", dark)
		}
	}
}
