package license

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/fstest"
	"time"
)

func TestLicenseActivation(t *testing.T) {
	t.Parallel()

	pubKey, privKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const keyID = 123

	tnow := time.Now()

	lm := &LicenseMessage{
		KeyID:      keyID,
		UserID:     "userID",
		ProductID:  "productID",
		Expiration: tnow.Add(1 * time.Hour),
	}

	message, err := lm.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}

	signature := ed25519.Sign(privKey, message)

	license := &SignedMessage{
		Message:   base64.StdEncoding.EncodeToString(message),
		Signature: base64.StdEncoding.EncodeToString(signature),
	}

	js, err := json.Marshal(&license)
	if err != nil {
		t.Fatal(err)
	}

	msg, err := VerifyActivation(t.Context(), js, []*ActivationKey{{keyID, pubKey}}, tnow)
	if err != nil {
		t.Fatal(err)
	}

	if (msg.UserID != lm.UserID) || (msg.ProductID != lm.ProductID) {
		t.Error("userID or productID do not match in the parsed license message")
	}
}

func TestRSAActivation(t *testing.T) {
	t.Parallel()

	key, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	const keyID = 42
	edKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := loadActivationKeys(t.Context(), fstest.MapFS{
		"public.keys":   {Data: fmt.Appendf(nil, `[{"KeyID":41,"KeyData":%q}]`, base64.StdEncoding.EncodeToString(edKey))},
		"public-2.keys": {Data: fmt.Appendf(nil, `[{"KeyID":%d,"KeyType":"rsa","KeyData":%q}]`, keyID, base64.StdEncoding.EncodeToString(der))},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := findKeyByID(keys, 41)
	if err != nil || !edKey.Equal(legacy.Data) {
		t.Fatalf("legacy key was not loaded alongside the RSA key: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	want := LicenseMessage{
		KeyID:      keyID,
		UserID:     "test user",
		ProductID:  "test product",
		Expiration: now.Add(time.Hour),
	}
	payload, err := want.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	for _, tc := range []struct {
		name       string
		saltLength int
		tamper     bool
		verifyAt   time.Time
		wantErr    error
	}{
		{name: "valid", saltLength: 32, verifyAt: now},
		{name: "expired", saltLength: 32, verifyAt: now.Add(2 * time.Hour), wantErr: errActivationExpired},
		{name: "tampered", saltLength: 32, tamper: true, verifyAt: now, wantErr: errActivationSignature},
		{name: "incorrect PSS salt length", saltLength: 31, verifyAt: now, wantErr: errActivationSignature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signature, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: tc.saltLength})
			if err != nil {
				t.Fatal(err)
			}
			msg := payload
			if tc.tamper {
				msg = append([]byte(nil), payload...)
				msg[len(msg)-1] ^= 1
			}
			data, err := json.Marshal(SignedMessage{
				Message:   base64.StdEncoding.EncodeToString(msg),
				Signature: base64.StdEncoding.EncodeToString(signature),
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := VerifyActivation(t.Context(), data, keys, tc.verifyAt)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("VerifyActivation error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && (got.KeyID != want.KeyID || got.UserID != want.UserID || got.ProductID != want.ProductID || !got.Expiration.Equal(want.Expiration)) {
				t.Errorf("unexpected activation message: %+v", got)
			}
		})
	}
}

func TestLicenseMessageRejectsTruncatedVariableLengthFields(t *testing.T) {
	tests := map[string][]byte{
		"user ID":           make([]byte, 17),
		"product ID length": make([]byte, 17),
		"product ID":        make([]byte, 17),
		"expiration":        make([]byte, 17),
	}
	binary.LittleEndian.PutUint32(tests["user ID"][5:9], 64)
	binary.LittleEndian.PutUint32(tests["product ID length"][5:9], 8)
	binary.LittleEndian.PutUint32(tests["product ID"][9:13], 100)
	binary.LittleEndian.PutUint32(tests["expiration"][9:13], 1)

	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			message := &LicenseMessage{}
			if err := message.UnmarshalBinary(data); !errors.Is(err, io.ErrShortBuffer) {
				t.Fatalf("expected io.ErrShortBuffer, got %v", err)
			}
		})
	}
}
