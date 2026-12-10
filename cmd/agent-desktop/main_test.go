package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveAndReadHubURL(t *testing.T) {
	dir := t.TempDir()
	if err := saveHubURL(dir, "https://hub.example.com/"); err != nil {
		t.Fatal(err)
	}
	got, err := readHubURL(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://hub.example.com" {
		t.Fatalf("hub url = %q", got)
	}
	info, err := os.Stat(filepath.Join(dir, "hub-url"))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("hub-url mode = %o, want 0600", mode)
	}
	if err := saveHubURL(dir, "   "); err == nil {
		t.Fatal("empty hub url must be rejected")
	}
}
