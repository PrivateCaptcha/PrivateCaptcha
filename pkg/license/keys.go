package license

import (
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
)

const rsaKeyBits = 4096

//go:embed *.keys
var embeddedKeys embed.FS

type hardcodedKey struct {
	KeyID   int    `json:"KeyID"`
	KeyData string `json:"KeyData"`
	KeyType string `json:"KeyType"`
}

func activationKeys(hardcodedKeys []*hardcodedKey) ([]*ActivationKey, error) {
	keys := make([]*ActivationKey, 0, len(hardcodedKeys))
	for _, k := range hardcodedKeys {
		publicKey, err := base64.StdEncoding.DecodeString(k.KeyData)
		if err != nil {
			return nil, err
		}

		switch k.KeyType {
		case "", "ed25519":
			if len(publicKey) != ed25519.PublicKeySize {
				slog.Error("Skipping activation key with invalid size", "keyID", k.KeyID, "expected", ed25519.PublicKeySize, "actual", len(publicKey))
				continue
			}
			keys = append(keys, &ActivationKey{
				ID:   k.KeyID,
				Data: ed25519.PublicKey(publicKey),
			})
		case "rsa":
			parsed, err := x509.ParsePKIXPublicKey(publicKey)
			if err != nil {
				return nil, fmt.Errorf("parse RSA activation key %d: %w", k.KeyID, err)
			}
			key, ok := parsed.(*rsa.PublicKey)
			if !ok || key.N.BitLen() != rsaKeyBits {
				return nil, fmt.Errorf("activation key %d: expected an RSA-%d public key", k.KeyID, rsaKeyBits)
			}
			keys = append(keys, &ActivationKey{
				ID:   k.KeyID,
				Data: key,
			})
		default:
			return nil, fmt.Errorf("activation key %d: unsupported key type %q", k.KeyID, k.KeyType)
		}
	}
	return keys, nil
}

func ActivationKeys() ([]*ActivationKey, error) {
	return loadActivationKeys(embeddedKeys)
}

func loadActivationKeys(keyFiles fs.FS) ([]*ActivationKey, error) {
	var parsedKeys []*hardcodedKey

	files, err := fs.ReadDir(keyFiles, ".")
	if err != nil {
		return nil, err
	}

	for _, file := range files {
		if file.IsDir() {
			continue
		}

		content, err := fs.ReadFile(keyFiles, file.Name())
		if err != nil {
			return nil, err
		}

		var keysFromFile []*hardcodedKey
		if err := json.Unmarshal(content, &keysFromFile); err != nil {
			return nil, err
		}

		parsedKeys = append(parsedKeys, keysFromFile...)
	}

	return activationKeys(parsedKeys)
}
