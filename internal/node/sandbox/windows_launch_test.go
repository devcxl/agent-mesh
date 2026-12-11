//go:build windows

package sandbox

import (
	"testing"
	"unsafe"
)

// These tests compile and run only on Windows; on Linux CI they are validated by
// GOOS=windows go build/vet.

func TestStartupInfoExLayout(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("layout assertions are for windows/amd64")
	}
	if got := unsafe.Sizeof(startupInfoExW{}); got != 112 {
		t.Fatalf("STARTUPINFOEXW size = %d, want 112", got)
	}
	if got := unsafe.Offsetof(startupInfoExW{}.ProcThreadAttributeList); got != 104 {
		t.Fatalf("lpAttributeList offset = %d, want 104", got)
	}
	if got := unsafe.Sizeof(securityCapabilities{}); got != 24 {
		t.Fatalf("SECURITY_CAPABILITIES size = %d, want 24", got)
	}
}

func TestSIDFromStringRoundTrip(t *testing.T) {
	sid, err := sidFromString("S-1-15-2-1-2-3")
	if err != nil {
		t.Skipf("ConvertStringSidToSidW unavailable: %v", err)
	}
	if sid == nil {
		t.Fatal("nil SID")
	}
	freeLocalSID(sid)
}

func TestCurrentProcessToken(t *testing.T) {
	token, err := currentProcessToken()
	if err != nil {
		t.Skipf("OpenProcessToken unavailable: %v", err)
	}
	if token == 0 {
		t.Fatal("zero token")
	}
	_ = token.Close()
}

func TestBuildSecurityCapabilitiesAttributes(t *testing.T) {
	sid, err := sidFromString("S-1-15-2-1-2-3")
	if err != nil {
		t.Skipf("SID conversion unavailable: %v", err)
	}
	defer freeLocalSID(sid)
	buf, sc, handles, err := buildSecurityCapabilitiesAttributes(sid, nil)
	if err != nil {
		t.Skipf("attribute list unavailable: %v", err)
	}
	if len(buf) == 0 || sc == nil || len(handles) != 0 {
		t.Fatalf("unexpected attribute list result: len=%d sc=%v handles=%v", len(buf), sc, handles)
	}
	deleteAttributeList(&buf[0])
}

func TestGrantArgsUseAppContainerSID(t *testing.T) {
	args, err := BuildAppContainerGrantArgs(`C:\Windows\Temp`, "S-1-15-2-1-2-3", false)
	if err != nil {
		t.Fatalf("grant args: %v", err)
	}
	if len(args) != 4 || args[1] != "/grant" || args[3] != "/T" {
		t.Fatalf("unexpected grant args: %v", args)
	}
}

func TestCreateInheritablePipe(t *testing.T) {
	r, w, err := createInheritablePipe()
	if err != nil {
		t.Fatalf("createInheritablePipe: %v", err)
	}
	defer closeHandle(r)
	defer closeHandle(w)
	if r == 0 || w == 0 {
		t.Fatalf("zero handles: r=%d w=%d", r, w)
	}
}
