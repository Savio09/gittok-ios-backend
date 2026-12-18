package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
)

// GitHubOAuthConfig holds optional settings for read-only (read:user) GitHub
// account linking. When all fields are empty, GitHub linking is cleanly disabled.
// Partial configuration fails loudly at startup so tokens are never stored unencrypted.
type GitHubOAuthConfig struct {
	ClientID          string
	ClientSecret      string
	CallbackURL       string
	EncryptionKey     []byte
	AppRedirectScheme string
}

// Enabled reports whether GitHub OAuth linking is fully configured.
func (c GitHubOAuthConfig) Enabled() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.CallbackURL != "" && len(c.EncryptionKey) == 32
}

func loadGitHubOAuth() (GitHubOAuthConfig, error) {
	cfg := GitHubOAuthConfig{
		ClientID:          strings.TrimSpace(os.Getenv("GITHUB_OAUTH_CLIENT_ID")),
		ClientSecret:      strings.TrimSpace(os.Getenv("GITHUB_OAUTH_CLIENT_SECRET")),
		CallbackURL:       strings.TrimSpace(os.Getenv("GITHUB_OAUTH_CALLBACK_URL")),
		AppRedirectScheme: strings.TrimSpace(os.Getenv("GITHUB_OAUTH_APP_REDIRECT")),
	}
	if cfg.AppRedirectScheme == "" {
		cfg.AppRedirectScheme = "dev.gittok.ios://github-oauth"
	}
	rawKey := strings.TrimSpace(os.Getenv("GITHUB_TOKEN_ENCRYPTION_KEY"))

	anySet := cfg.ClientID != "" || cfg.ClientSecret != "" || cfg.CallbackURL != "" || rawKey != ""
	if !anySet {
		return cfg, nil
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.CallbackURL == "" || rawKey == "" {
		return GitHubOAuthConfig{}, errors.New("GitHub OAuth requires GITHUB_OAUTH_CLIENT_ID, GITHUB_OAUTH_CLIENT_SECRET, GITHUB_OAUTH_CALLBACK_URL, and GITHUB_TOKEN_ENCRYPTION_KEY together")
	}
	u, err := url.Parse(cfg.CallbackURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return GitHubOAuthConfig{}, errors.New("GITHUB_OAUTH_CALLBACK_URL must be a valid HTTP(S) URL")
	}
	key, err := decodeEncryptionKey(rawKey)
	if err != nil {
		return GitHubOAuthConfig{}, fmt.Errorf("GITHUB_TOKEN_ENCRYPTION_KEY: %w", err)
	}
	cfg.EncryptionKey = key
	return cfg, nil
}

func decodeEncryptionKey(raw string) ([]byte, error) {
	if len(raw) == 64 {
		if b, err := hex.DecodeString(raw); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(raw); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, errors.New("must decode to exactly 32 bytes (64 hex chars or base64)")
}

// EncryptToken encrypts a secret string using AES-256-GCM with a random 12-byte nonce.
func EncryptToken(key []byte, plaintext string) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, []byte(plaintext), nil), nil
}

// DecryptToken decrypts an AES-256-GCM ciphertext produced by EncryptToken.
func DecryptToken(key, ciphertext []byte) (string, error) {
	if len(key) != 32 {
		return "", errors.New("encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return "", errors.New("ciphertext too short")
	}
	nonce := ciphertext[:gcm.NonceSize()]
	plain, err := gcm.Open(nil, nonce, ciphertext[gcm.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
