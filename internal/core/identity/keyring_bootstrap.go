package identity

import (
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

// ResolveKeyRingSource returns inline rawKeys when non-empty, or reads key ring
// entries from keysFile when configured.
func ResolveKeyRingSource(rawKeys, keysFile string) (string, error) {
	if strings.TrimSpace(rawKeys) != "" || strings.TrimSpace(keysFile) == "" {
		return rawKeys, nil
	}
	return ReadKeyRingFile(strings.TrimSpace(keysFile))
}

// BuildTicketSigner constructs a *ticket.Signer from inline key ring entries,
// a key ring file, or a legacy single secret.
func BuildTicketSigner(rawKeys, keysFile, legacySecret string) (*ticket.Signer, error) {
	resolved, err := ResolveKeyRingSource(rawKeys, keysFile)
	if err != nil {
		return nil, fmt.Errorf("read ticket keys file: %w", err)
	}
	ring, err := ticket.ParseKeyRing(resolved, legacySecret)
	if err != nil {
		return nil, fmt.Errorf("init ticket key ring: %w", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		return nil, fmt.Errorf("init ticket signer: %w", err)
	}
	return signer, nil
}

// BuildWorkerAuthenticator constructs a *workerwire.Authenticator when any key
// ring source or legacy shared secret is configured, or returns (nil, nil) when
// worker authentication is disabled.
func BuildWorkerAuthenticator(rawKeys, keysFile, legacySecret string) (*workerwire.Authenticator, error) {
	resolved, err := ResolveKeyRingSource(rawKeys, keysFile)
	if err != nil {
		return nil, fmt.Errorf("read worker keys file: %w", err)
	}
	if strings.TrimSpace(resolved) == "" && legacySecret == "" {
		return nil, nil
	}
	ring, err := workerwire.ParseKeyRing(resolved, legacySecret)
	if err != nil {
		return nil, fmt.Errorf("init worker key ring: %w", err)
	}
	auth, err := workerwire.NewAuthenticatorWithKeyRing(ring)
	if err != nil {
		return nil, fmt.Errorf("init worker authenticator: %w", err)
	}
	return auth, nil
}
