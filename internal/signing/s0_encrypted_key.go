package signing

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	s0KeyFormat     = "g8s.s0_key.v1"
	s0KeyIterations = 600_000
	// MinS0PassphraseLen is the shortest passphrase EncryptS0Key accepts, in bytes.
	MinS0PassphraseLen = 12
)

// ErrS0KeyUnlock reports a wrong passphrase or a modified key file.
var ErrS0KeyUnlock = errors.New("signing: cannot unlock the S0 key: wrong passphrase or damaged file")

type encryptedS0Key struct {
	Format     string `json:"format"`
	KDF        string `json:"kdf"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// EncryptS0Key seals the S0 private key with a passphrase. A coordinator that
// can read the operator's files still cannot sign with the result.
func EncryptS0Key(priv ed25519.PrivateKey, passphrase []byte) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("signing: malformed S0 private key")
	}
	if len(passphrase) < MinS0PassphraseLen {
		return nil, fmt.Errorf("signing: the S0 passphrase needs at least %d characters", MinS0PassphraseLen)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("signing: read random salt: %w", err)
	}
	aead, err := s0KeyCipher(passphrase, salt, s0KeyIterations)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("signing: read random nonce: %w", err)
	}
	data, err := json.MarshalIndent(encryptedS0Key{
		Format: s0KeyFormat, KDF: "pbkdf2-sha256", Iterations: s0KeyIterations,
		Salt: hex.EncodeToString(salt), Nonce: hex.EncodeToString(nonce),
		Ciphertext: hex.EncodeToString(aead.Seal(nil, nonce, priv, []byte(s0KeyFormat))),
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("signing: encode S0 key: %w", err)
	}
	return append(data, '\n'), nil
}

// IsEncryptedS0Key reports whether data is a key file written by EncryptS0Key.
func IsEncryptedS0Key(data []byte) bool {
	var file encryptedS0Key
	return json.Unmarshal(data, &file) == nil && file.Format == s0KeyFormat
}

// DecryptS0Key opens a key file written by EncryptS0Key.
func DecryptS0Key(data, passphrase []byte) (ed25519.PrivateKey, error) {
	var file encryptedS0Key
	if err := json.Unmarshal(data, &file); err != nil || file.Format != s0KeyFormat {
		return nil, errors.New("signing: not an encrypted S0 key file")
	}
	// The count comes from the file: a small one would weaken nothing already
	// sealed, but a huge one would hang the operator's terminal.
	if file.KDF != "pbkdf2-sha256" || file.Iterations < 1 || file.Iterations > 10*s0KeyIterations {
		return nil, errors.New("signing: unsupported S0 key derivation settings")
	}
	salt, saltErr := hex.DecodeString(file.Salt)
	nonce, nonceErr := hex.DecodeString(file.Nonce)
	sealed, sealedErr := hex.DecodeString(file.Ciphertext)
	if err := errors.Join(saltErr, nonceErr, sealedErr); err != nil {
		return nil, fmt.Errorf("signing: decode S0 key file: %w", err)
	}
	aead, err := s0KeyCipher(passphrase, salt, file.Iterations)
	if err != nil {
		return nil, err
	}
	if len(nonce) != aead.NonceSize() {
		return nil, ErrS0KeyUnlock
	}
	raw, err := aead.Open(nil, nonce, sealed, []byte(s0KeyFormat))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, ErrS0KeyUnlock
	}
	priv := ed25519.PrivateKey(raw)
	if !bytes.Equal(ed25519.NewKeyFromSeed(priv.Seed()), priv) {
		return nil, ErrS0KeyUnlock
	}
	return priv, nil
}

func s0KeyCipher(passphrase, salt []byte, iterations int) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, string(passphrase), salt, iterations, 32)
	if err != nil {
		return nil, fmt.Errorf("signing: derive S0 key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("signing: S0 key cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("signing: S0 key cipher mode: %w", err)
	}
	return aead, nil
}
