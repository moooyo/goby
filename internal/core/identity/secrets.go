package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/moooyo/goby/internal/kernel/ticket"
)

const (
	minTicketSecretBytes = 32
	maxSecretsFileBytes  = 64 << 10
)

type autoSecretsFile struct {
	TicketSecret string `json:"ticket_secret"`
}

func ticketSecretEpoch(secret string) uint32 {
	sum := sha256.Sum256([]byte("goby.ticket.epoch.v1:" + secret))
	ep := binary.BigEndian.Uint32(sum[:4])
	if ep == 0 {
		ep = 1
	}
	return ep
}

// BuildTicketSigner constructs a *ticket.Signer from a primary secret and an
// optional previous secret for zero-downtime key rotation. Each secret gets a
// deterministic non-zero epoch derived from its SHA-256 digest so adding,
// removing, or advancing previousSecret never renumbers an active key epoch
// and secrets containing ',' or ':' are accepted directly.
func BuildTicketSigner(secret, previousSecret string) (*ticket.Signer, error) {
	sec := strings.TrimSpace(secret)
	prev := strings.TrimSpace(previousSecret)
	if sec == "" {
		return nil, fmt.Errorf("init ticket signer: ticket secret (>=%d bytes) is required", minTicketSecretBytes)
	}
	if len(sec) < minTicketSecretBytes {
		return nil, fmt.Errorf("init ticket key ring: %w", ticket.ErrWeakSecret)
	}
	activeEpoch := ticketSecretEpoch(sec)
	keys := map[uint32][]byte{
		activeEpoch: []byte(sec),
	}
	if prev != "" {
		if len(prev) < minTicketSecretBytes {
			return nil, fmt.Errorf("init ticket key ring: %w", ticket.ErrWeakSecret)
		}
		if prev != sec {
			prevEpoch := ticketSecretEpoch(prev)
			if prevEpoch == activeEpoch {
				return nil, fmt.Errorf("init ticket key ring: duplicate key epoch %d", prevEpoch)
			}
			keys[prevEpoch] = []byte(prev)
		}
	}
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: activeEpoch,
		Keys:        keys,
	})
	if err != nil {
		return nil, fmt.Errorf("init ticket signer: %w", err)
	}
	return signer, nil
}

// EnsureAutoTicketSecret returns currentSecret when already configured, or
// loads/generates and persists a signing secret at the configured state path.
func EnsureAutoTicketSecret(secretsFile, currentSecret string) (string, string, error) {
	if strings.TrimSpace(currentSecret) != "" {
		return currentSecret, secretsFile, nil
	}

	secretsPath := strings.TrimSpace(secretsFile)
	if secretsPath == "" {
		return "", "", errors.New("config: auto ticket secret requires GOBY_SECRETS_FILE on persistent storage")
	}
	if strings.ContainsAny(secretsPath, "\x00\r\n") {
		return "", "", errors.New("config: GOBY_SECRETS_FILE contains control characters")
	}

	var stored autoSecretsFile
	if f, err := os.Open(secretsPath); err == nil {
		raw, readErr := io.ReadAll(io.LimitReader(f, maxSecretsFileBytes+1))
		_ = f.Close()
		if readErr != nil {
			return "", "", fmt.Errorf("config: read auto-secrets file %q: %w", secretsPath, readErr)
		}
		if len(raw) > maxSecretsFileBytes {
			return "", "", fmt.Errorf("config: auto-secrets file %q exceeds %d bytes", secretsPath, maxSecretsFileBytes)
		}
		if err := json.Unmarshal(raw, &stored); err != nil {
			return "", "", fmt.Errorf("config: parse auto-secrets file %q: %w", secretsPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("config: open auto-secrets file %q: %w", secretsPath, err)
	}

	if len(stored.TicketSecret) < minTicketSecretBytes {
		sec, err := generateRandomSecret()
		if err != nil {
			return "", "", fmt.Errorf("config: generate ticket secret: %w", err)
		}
		stored.TicketSecret = sec
		if err := writeAutoSecretsAtomic(secretsPath, stored); err != nil {
			return "", "", err
		}
	}
	return stored.TicketSecret, secretsPath, nil
}

func generateRandomSecret() (string, error) {
	buf := make([]byte, minTicketSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func writeAutoSecretsAtomic(path string, payload autoSecretsFile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: create auto-secrets directory %q: %w", dir, err)
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal auto-secrets: %w", err)
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(dir, ".goby-secrets-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp auto-secrets file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: chmod temp auto-secrets file: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: write temp auto-secrets file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: sync temp auto-secrets file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close temp auto-secrets file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("config: rename auto-secrets file: %w", err)
	}
	cleanup = false
	return nil
}
