package main

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

type wgKeyPair struct {
	PrivateKey string
	PublicKey  string
}

// generateWireGuardKeyPair produces a clamped Curve25519 keypair encoded
// exactly like `wg genkey`/`wg pubkey` (base64 of 32 bytes). The private key
// is kept only in memory or the separate 0600 key file.
func generateWireGuardKeyPair() (wgKeyPair, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return wgKeyPair{}, fmt.Errorf("generate wireguard private key: %w", err)
	}
	// Curve25519 scalar clamping, matching wg genkey.
	raw[0] &= 248
	raw[31] &= 127
	raw[31] |= 64
	priv := base64.StdEncoding.EncodeToString(raw[:])
	for i := range raw {
		raw[i] = 0
	}
	pub, err := wgclient.PublicKeyFromPrivate(priv)
	if err != nil {
		return wgKeyPair{}, fmt.Errorf("derive wireguard public key: %w", err)
	}
	return wgKeyPair{PrivateKey: priv, PublicKey: pub}, nil
}

// loadOrGenerateWireGuardKeyPair reuses an existing valid 0600 key file when
// present (idempotent setup re-runs keep the public key enrolled at the Hub),
// otherwise generates a fresh pair.
func loadOrGenerateWireGuardKeyPair(privateKey string) (wgKeyPair, error) {
	priv := strings.TrimSpace(privateKey)
	if priv != "" {
		pub, err := wgclient.PublicKeyFromPrivate(priv)
		if err != nil {
			return wgKeyPair{}, fmt.Errorf("invalid WireGuard private key: %w", err)
		}
		return wgKeyPair{PrivateKey: priv, PublicKey: pub}, nil
	}
	return generateWireGuardKeyPair()
}
