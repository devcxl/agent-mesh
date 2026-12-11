//go:build windows

package main

import (
	"strings"
	"testing"
)

func TestExtractWindowsServiceArgs(t *testing.T) {
	rest, name, run := extractWindowsServiceArgs([]string{
		"--run-service",
		"--service-name=custom-node",
		"--hub-url=http://127.0.0.1:7443",
	})
	if !run {
		t.Fatal("--run-service was not detected")
	}
	if name != "custom-node" {
		t.Fatalf("service name = %q", name)
	}
	if len(rest) != 1 || rest[0] != "--hub-url=http://127.0.0.1:7443" {
		t.Fatalf("unexpected remaining args: %v", rest)
	}

	rest, name, run = extractWindowsServiceArgs([]string{"--service-name", "two-token", "--lease-seconds=30"})
	if run {
		t.Fatal("console run must not be treated as a service")
	}
	if name != "two-token" || len(rest) != 1 || rest[0] != "--lease-seconds=30" {
		t.Fatalf("unexpected parse: name=%q rest=%v", name, rest)
	}

	_, name, _ = extractWindowsServiceArgs(nil)
	if name != defaultWindowsServiceName {
		t.Fatalf("default service name = %q", name)
	}
}

func TestPipeSecurityDescriptorRestrictsCurrentUser(t *testing.T) {
	sddl, err := pipeSecurityDescriptor()
	if err != nil {
		t.Skipf("cannot read process token: %v", err)
	}
	if !strings.HasPrefix(sddl, "D:P(A;;GA;;;S-1-") {
		t.Fatalf("unexpected pipe SDDL: %q", sddl)
	}
	sid, err := currentUserSID()
	if err != nil {
		t.Skipf("cannot read process token: %v", err)
	}
	if !strings.Contains(sddl, sid) {
		t.Fatalf("pipe SDDL %q does not grant the current user SID %s", sddl, sid)
	}
	if strings.Contains(sddl, ";WD)") || strings.Contains(sddl, ";AU)") || strings.Contains(sddl, ";BU)") {
		t.Fatalf("pipe SDDL must not grant Everyone/Authenticated Users/Users: %q", sddl)
	}
}

func TestNormalizePipePath(t *testing.T) {
	cases := map[string]string{
		`\\.\pipe\agent-mesh-node`: `\\.\pipe\agent-mesh-node`,
		`agent-mesh-node`:          `\\.\pipe\agent-mesh-node`,
		`/agent-mesh-node`:         `\\.\pipe\agent-mesh-node`,
		``:                         ``,
	}
	for in, want := range cases {
		if got := normalizePipePath(in); got != want {
			t.Fatalf("normalizePipePath(%q) = %q, want %q", in, got, want)
		}
	}
}
