package maintenance

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/license"
)

func TestFetchActivationRequestsV2AndAcceptsLegacyResponse(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const keyID = 42
	now := time.Now()
	msg := &license.LicenseMessage{
		KeyID:      keyID,
		Expiration: now.Add(time.Hour),
	}
	payload, err := msg.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	legacy := license.SignedMessage{
		Message:   base64.StdEncoding.EncodeToString(payload),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, payload)),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-PC-License-Version"); got != "2" {
			t.Errorf("X-PC-License-Version = %q, want 2", got)
		}
		if got := r.PostFormValue("version"); got != "test-version" {
			t.Errorf("application version form field = %q, want test-version", got)
		}
		if err := json.NewEncoder(w).Encode(legacy); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	data, err := doFetchActivation(t.Context(), server.URL, "test-license-key", "test-hwid", "test-version", "community")
	if err != nil {
		t.Fatal(err)
	}
	keys := []*license.ActivationKey{
		{
			ID:   keyID,
			Data: pub,
		},
	}
	if _, err := license.VerifyActivation(t.Context(), data, keys, now); err != nil {
		t.Fatalf("legacy response did not verify: %v", err)
	}
}
