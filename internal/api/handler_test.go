package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestWebhookSignature(t *testing.T) {
	payload := []byte(`{"event":"project.created"}`)
	sig := SignWebhook("secret", payload, "1700000000")
	if !VerifyWebhookSignature("secret", payload, "1700000000", sig) {
		t.Fatal("signature did not verify")
	}
	if VerifyWebhookSignature("wrong", payload, "1700000000", sig) {
		t.Fatal("wrong secret verified")
	}
}
func TestHashKeyIsDeterministic(t *testing.T) {
	if HashKey("key") == HashKey("other") {
		t.Fatal("invalid key hash")
	}
}

// TestSecretsOfAnEarlierRelease were sealed with the secret of sessions.
func TestSecretsOfAnEarlierRelease(t *testing.T) {
	key := sha256.Sum256([]byte("session-secret"))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	sealed := hex.EncodeToString(gcm.Seal(nonce, nonce, []byte("webhook-secret"), nil))
	if plain, err := openEarlier([]byte("session-secret"), sealed); err != nil || plain != "webhook-secret" {
		t.Fatalf("%q, %v", plain, err)
	}
	for _, with := range []string{"", "another"} {
		if _, err := openEarlier([]byte(with), sealed); err == nil {
			t.Errorf("opened with %q", with)
		}
	}
}
