package license

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"testing/fstest"
)

func TestActivationKeys(t *testing.T) {
	t.Parallel()

	keys, err := ActivationKeys(t.Context())
	if err != nil {
		t.Fatalf("Failed to get activation keys: %v", err)
	}

	// The release workflow compares the compiled keys against the restored files.
	dir := os.Getenv("ACTIVATION_KEYS_SOURCE_DIR")
	if dir == "" {
		return
	}
	restored, err := loadActivationKeys(t.Context(), os.DirFS(dir))
	if err != nil {
		t.Fatalf("Failed to load restored activation keys: %v", err)
	}
	if len(restored) == 0 {
		t.Fatal("No activation keys restored for release")
	}
	if len(keys) != len(restored) {
		t.Fatalf("Embedded %d activation keys, restored %d", len(keys), len(restored))
	}
	for i, key := range keys {
		if !reflect.DeepEqual(key, restored[i]) {
			t.Fatalf("Embedded activation key %d differs from restored activation key %d at position %d", key.ID, restored[i].ID, i+1)
		}
	}
}

func TestLoadActivationKeysRejectsInvalidSets(t *testing.T) {
	t.Parallel()

	pubKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf(`{"KeyID":42,"KeyData":%q}`, base64.StdEncoding.EncodeToString(pubKey))
	wrongParams, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	wrongParamsDER, err := x509.MarshalPKIXPublicKey(wrongParams.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	edDER, err := x509.MarshalPKIXPublicKey(pubKey)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		files   fstest.MapFS
		wantErr error
	}{
		{
			name: "duplicate ID in one file",
			files: fstest.MapFS{
				"public.keys": {Data: []byte("[" + key + "," + key + "]")},
			},
			wantErr: errDuplicateActivationKeyID,
		},
		{
			name: "duplicate ID across parts",
			files: fstest.MapFS{
				"public.keys":   {Data: []byte("[" + key + "]")},
				"public-2.keys": {Data: []byte("[" + key + "]")},
			},
			wantErr: errDuplicateActivationKeyID,
		},
		{
			name: "wrong Ed25519 size alongside a valid key",
			files: fstest.MapFS{
				"public.keys": {Data: []byte(`[` + key + `,{"KeyID":43,"KeyData":"AQ=="}]`)},
			},
			wantErr: errInvalidActivationKey,
		},
		{
			name: "malformed ML-DSA-44 public key",
			files: fstest.MapFS{
				"public.keys": {Data: []byte(`[{"KeyID":43,"KeyType":"mldsa44","KeyData":"AQ=="}]`)},
			},
			wantErr: errInvalidActivationKey,
		},
		{
			name: "ML-DSA-65 key labeled ML-DSA-44",
			files: fstest.MapFS{
				"public.keys": {Data: fmt.Appendf(nil, `[{"KeyID":43,"KeyType":"mldsa44","KeyData":%q}]`, base64.StdEncoding.EncodeToString(wrongParamsDER))},
			},
			wantErr: errInvalidActivationKey,
		},
		{
			name: "Ed25519 key labeled ML-DSA-44",
			files: fstest.MapFS{
				"public.keys": {Data: fmt.Appendf(nil, `[{"KeyID":43,"KeyType":"mldsa44","KeyData":%q}]`, base64.StdEncoding.EncodeToString(edDER))},
			},
			wantErr: errInvalidActivationKey,
		},
		{
			name: "null key record",
			files: fstest.MapFS{
				"public.keys": {Data: []byte(`[null]`)},
			},
			wantErr: errInvalidActivationKey,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadActivationKeys(t.Context(), tc.files)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("loadActivationKeys error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestActivationKeysFromHardcoded(t *testing.T) {
	t.Parallel()

	pubKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	hardcodedKeys := []*hardcodedKey{
		{
			KeyID:   1,
			KeyData: base64.StdEncoding.EncodeToString(pubKey),
		},
		{
			KeyID:   2,
			KeyData: base64.StdEncoding.EncodeToString(pubKey),
		},
	}

	keys, err := activationKeys(t.Context(), "public.keys", hardcodedKeys)
	if err != nil {
		t.Fatalf("Failed to convert hardcoded keys: %v", err)
	}

	if len(keys) != 2 {
		t.Errorf("Expected 2 keys, got %d", len(keys))
	}

	if keys[0].ID != 1 {
		t.Errorf("Expected key ID 1, got %d", keys[0].ID)
	}

	if keys[1].ID != 2 {
		t.Errorf("Expected key ID 2, got %d", keys[1].ID)
	}
}

func TestActivationKeysFromHardcodedInvalidBase64(t *testing.T) {
	t.Parallel()

	hardcodedKeys := []*hardcodedKey{
		{
			KeyID:   1,
			KeyData: "not-valid-base64!@#$",
		},
	}

	_, err := activationKeys(t.Context(), "public.keys", hardcodedKeys)
	if !errors.Is(err, errInvalidActivationKey) {
		t.Errorf("activationKeys error = %v, want %v", err, errInvalidActivationKey)
	}
}

func TestActivationKeysEmptyInput(t *testing.T) {
	t.Parallel()

	keys, err := activationKeys(t.Context(), "public.keys", []*hardcodedKey{})
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	if len(keys) != 0 {
		t.Errorf("Expected 0 keys, got %d", len(keys))
	}
}

func TestActivationKeyStructure(t *testing.T) {
	t.Parallel()

	pubKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	key := &ActivationKey{
		ID:   42,
		Data: pubKey,
	}

	if key.ID != 42 {
		t.Errorf("Expected ID 42, got %d", key.ID)
	}

	if !pubKey.Equal(key.Data) {
		t.Error("Expected activation key data to retain the Ed25519 public key")
	}
}
