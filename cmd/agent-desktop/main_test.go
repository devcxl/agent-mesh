package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveAndReadLocale(t *testing.T) {
	dir := t.TempDir()
	if err := saveLocale(dir, "zh-CN"); err != nil {
		t.Fatal(err)
	}
	got, err := readLocale(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "zh-CN" {
		t.Fatalf("locale = %q", got)
	}
	info, err := os.Stat(filepath.Join(dir, "locale"))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("locale mode = %o, want 0600", mode)
	}
	if err := saveLocale(dir, "fr"); err == nil {
		t.Fatal("unsupported locale must be rejected")
	}
	if err := saveLocale(dir, "system"); err != nil {
		t.Fatalf("system locale must persist: %v", err)
	}
	if got, _ := readLocale(dir); got != "system" {
		t.Fatalf("system locale = %q", got)
	}
}

func TestSaveAndReadTheme(t *testing.T) {
	dir := t.TempDir()
	if err := saveTheme(dir, "dark"); err != nil {
		t.Fatal(err)
	}
	got, err := readTheme(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "dark" {
		t.Fatalf("theme = %q", got)
	}
	if err := saveTheme(dir, "neon"); err == nil {
		t.Fatal("unsupported theme must be rejected")
	}
	if err := saveTheme(dir, "system"); err != nil {
		t.Fatal(err)
	}
	if got, _ := readTheme(dir); got != "system" {
		t.Fatalf("system theme = %q", got)
	}
}

func TestSaveAndReadNotifications(t *testing.T) {
	dir := t.TempDir()
	if got, err := readNotifications(dir); err == nil || !got {
		t.Fatalf("missing notifications file must default on, got %v/%v", got, err)
	}
	if err := saveNotifications(dir, false); err != nil {
		t.Fatal(err)
	}
	if got, err := readNotifications(dir); err != nil || got {
		t.Fatalf("notifications = %v/%v, want off", got, err)
	}
	if err := saveNotifications(dir, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := readNotifications(dir); !got {
		t.Fatal("notifications not restored to on")
	}
}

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
