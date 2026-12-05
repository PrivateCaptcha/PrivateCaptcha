package license

import (
	"context"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"path"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
)

const rsaKeyBits = 4096

var (
	errReadActivationKeys       = errors.New("failed to read activation keys")
	errParseActivationKeys      = errors.New("failed to parse activation keys")
	errInvalidActivationKey     = errors.New("invalid activation key")
	errDuplicateActivationKeyID = errors.New("duplicate activation key ID")
)

//go:embed *.keys
var embeddedKeys embed.FS

type hardcodedKey struct {
	KeyID   int    `json:"KeyID"`
	KeyData string `json:"KeyData"`
	KeyType string `json:"KeyType"`
}

func activationKeys(ctx context.Context, fileName string, hardcodedKeys []*hardcodedKey) ([]*ActivationKey, error) {
	logger := slog.With("file", fileName)
	keys := make([]*ActivationKey, 0, len(hardcodedKeys))
	for i, k := range hardcodedKeys {
		if k == nil {
			logger.ErrorContext(ctx, "Null activation key record", "record", i+1)
			return nil, errInvalidActivationKey
		}
		publicKey, err := base64.StdEncoding.DecodeString(k.KeyData)
		if err != nil {
			logger.ErrorContext(ctx, "Failed to decode activation key", "keyID", k.KeyID, common.ErrAttr(err))
			return nil, errInvalidActivationKey
		}

		switch k.KeyType {
		case "", "ed25519":
			if len(publicKey) != ed25519.PublicKeySize {
				logger.ErrorContext(ctx, "Invalid Ed25519 activation key size", "keyID", k.KeyID, "expectedBytes", ed25519.PublicKeySize, "actualBytes", len(publicKey))
				return nil, errInvalidActivationKey
			}
			keys = append(keys, &ActivationKey{
				ID:   k.KeyID,
				Data: ed25519.PublicKey(publicKey),
			})
		case "rsa":
			parsed, err := x509.ParsePKIXPublicKey(publicKey)
			if err != nil {
				logger.ErrorContext(ctx, "Failed to parse RSA activation key", "keyID", k.KeyID, common.ErrAttr(err))
				return nil, errInvalidActivationKey
			}
			key, ok := parsed.(*rsa.PublicKey)
			if !ok {
				logger.ErrorContext(ctx, "Expected an RSA public key", "keyID", k.KeyID)
				return nil, errInvalidActivationKey
			}
			if bits := key.N.BitLen(); bits != rsaKeyBits {
				logger.ErrorContext(ctx, "Invalid RSA activation key size", "keyID", k.KeyID, "expectedBits", rsaKeyBits, "actualBits", bits)
				return nil, errInvalidActivationKey
			}
			keys = append(keys, &ActivationKey{
				ID:   k.KeyID,
				Data: key,
			})
		default:
			logger.ErrorContext(ctx, "Unsupported activation key type", "keyID", k.KeyID, "keyType", k.KeyType)
			return nil, errInvalidActivationKey
		}
	}
	return keys, nil
}

func ActivationKeys(ctx context.Context) ([]*ActivationKey, error) {
	return loadActivationKeys(ctx, embeddedKeys)
}

func loadActivationKeys(ctx context.Context, keyFiles fs.FS) ([]*ActivationKey, error) {
	files, err := fs.ReadDir(keyFiles, ".")
	if err != nil {
		slog.ErrorContext(ctx, "Failed to list activation key files", common.ErrAttr(err))
		return nil, errReadActivationKeys
	}

	keys := make([]*ActivationKey, 0)
	seen := make(map[int]string)
	for _, file := range files {
		name := file.Name()
		if file.IsDir() || path.Ext(name) != ".keys" {
			continue
		}

		content, err := fs.ReadFile(keyFiles, name)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to read activation key file", "file", name, common.ErrAttr(err))
			return nil, errReadActivationKeys
		}

		var keysFromFile []*hardcodedKey
		if err := json.Unmarshal(content, &keysFromFile); err != nil {
			slog.ErrorContext(ctx, "Failed to parse activation key file", "file", name, common.ErrAttr(err))
			return nil, errParseActivationKeys
		}

		parsed, err := activationKeys(ctx, name, keysFromFile)
		if err != nil {
			return nil, err
		}
		for _, key := range parsed {
			if previous, ok := seen[key.ID]; ok {
				slog.ErrorContext(ctx, "Duplicate activation key ID", "file", name, "previousFile", previous, "keyID", key.ID)
				return nil, errDuplicateActivationKeyID
			}
			seen[key.ID] = name
		}
		keys = append(keys, parsed...)
	}

	return keys, nil
}
