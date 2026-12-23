package signing

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestEncryptedS0Key(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pass := []byte("a long enough passphrase")
	sealed, err := EncryptS0Key(priv, pass)
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncryptedS0Key(sealed) || strings.Contains(string(sealed), hex.EncodeToString(priv.Seed())) {
		t.Fatalf("key file is not sealed: %s", sealed)
	}
	got, err := DecryptS0Key(sealed, pass)
	if err != nil || !bytes.Equal(got, priv) {
		t.Fatalf("round trip: %v", err)
	}
	if _, err := DecryptS0Key(sealed, []byte("another passphrase")); !errors.Is(err, ErrS0KeyUnlock) {
		t.Errorf("wrong passphrase: %v", err)
	}
	for name, data := range map[string][]byte{
		"plain hex":   []byte(hex.EncodeToString(priv)),
		"huge count":  bytes.Replace(sealed, []byte("600000"), []byte("600000000"), 1),
		"other count": bytes.Replace(sealed, []byte("600000"), []byte("600001"), 1),
		"bad nonce":   bytes.Replace(sealed, []byte(`"nonce": "`), []byte(`"nonce": "00`), 1),
		"bad salt":    bytes.Replace(sealed, []byte(`"salt": "`), []byte(`"salt": "zz`), 1),
	} {
		if _, err := DecryptS0Key(data, pass); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := EncryptS0Key(priv, []byte("short")); err == nil {
		t.Error("short passphrase accepted")
	}
	if _, err := EncryptS0Key(priv[:10], pass); err == nil {
		t.Error("malformed key accepted")
	}
}
