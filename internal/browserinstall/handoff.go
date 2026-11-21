package browserinstall

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// The MAR website relays this envelope without being able to read it. Only the
// browser tab that generated the setup token can derive the key. The website
// decrypts with WebCrypto using the identical construction:
//
//	key   = HKDF-SHA256(secret=setup token (ASCII), salt=empty, info=handoffPurpose, 32 bytes)
//	aad   = handoffPurpose + "\x00" + installation + "\x00" + release
//	value = "v1." + base64url(12-byte random nonce || AES-256-GCM ciphertext and 16-byte tag)
const handoffPurpose = "mar-setup-handoff-v1"

type setupHandoff struct {
	Installation string `json:"installation"`
	Release      string `json:"release"`
	URL          string `json:"url"`
	Expires      int64  `json:"expires_at"`
}

// sealSetupHandoff encrypts only the verified dashboard URL and its binding.
// The browser appends its own setup token; no token enters the envelope.
func sealSetupHandoff(setupToken, installation, release, managementURL string, expires int64) (string, error) {
	if len(setupToken) != 43 || installation == "" || release == "" || managementURL == "" || expires <= 0 {
		return "", failure.New("setup handoff binding is invalid")
	}
	key, err := hkdf.Key(sha256.New, []byte(setupToken), nil, handoffPurpose, 32)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plaintext, err := json.Marshal(setupHandoff{Installation: installation, Release: release, URL: managementURL, Expires: expires})
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, plaintext, []byte(handoffPurpose+"\x00"+installation+"\x00"+release))
	return "v1." + base64.RawURLEncoding.EncodeToString(sealed), nil
}
