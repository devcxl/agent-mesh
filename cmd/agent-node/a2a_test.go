package main

import "testing"

func TestValidateA2AListenAddr(t *testing.T) {
	cases := []struct {
		name    string
		addr    string
		cidr    string
		wantErr bool
	}{
		{name: "wireguard mesh", addr: "10.66.0.2:7444", cidr: "10.66.0.0/16"},
		{name: "loopback v4", addr: "127.0.0.1:7444", cidr: "10.66.0.0/16"},
		{name: "loopback v6", addr: "[::1]:7444", cidr: "10.66.0.0/16"},
		{name: "public bind", addr: "0.0.0.0:7444", wantErr: true},
		{name: "private out of mesh", addr: "192.168.1.10:7444", wantErr: true},
		{name: "hostname", addr: "example.com:7444", wantErr: true},
		{name: "custom mesh", addr: "10.99.0.5:7444", cidr: "10.99.0.0/16"},
		{name: "missing port", addr: "10.66.0.2", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Loopback cases inherit the default mesh when empty.
			err := validateA2AListenAddr(tc.addr, tc.cidr)
			if tc.wantErr && err == nil {
				t.Fatalf("expected %q to be rejected", tc.addr)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected %q to be accepted: %v", tc.addr, err)
			}
		})
	}
}
