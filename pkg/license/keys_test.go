package license

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestActivationKeys(t *testing.T) {
	t.Parallel()

	keys, err := ActivationKeys()
	if err != nil {
		t.Fatalf("Failed to get activation keys: %v", err)
	}

	// The release workflow compares the compiled keys against the restored files.
	dir := os.Getenv("ACTIVATION_KEYS_SOURCE_DIR")
	if dir == "" {
		return
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.keys"))
	if err != nil {
		t.Fatal(err)
	}
	var wantIDs []int
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var records []struct{ KeyID int }
		if err := json.Unmarshal(data, &records); err != nil {
			t.Fatal(err)
		}
		for _, record := range records {
			wantIDs = append(wantIDs, record.KeyID)
		}
	}
	var gotIDs []int
	for _, key := range keys {
		gotIDs = append(gotIDs, key.ID)
	}
	slices.Sort(wantIDs)
	slices.Sort(gotIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Errorf("embedded activation key IDs = %v, want %v", gotIDs, wantIDs)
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

	keys, err := activationKeys(hardcodedKeys)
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

	_, err := activationKeys(hardcodedKeys)
	if err == nil {
		t.Error("Expected error for invalid base64 key data")
	}
}

func TestActivationKeysEmptyInput(t *testing.T) {
	t.Parallel()

	keys, err := activationKeys([]*hardcodedKey{})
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
