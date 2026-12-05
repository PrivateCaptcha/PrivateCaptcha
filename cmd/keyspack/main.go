package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
)

type hardcodedKey struct {
	KeyID   int    `json:"KeyID"`
	KeyData string `json:"KeyData"`
	KeyType string `json:"KeyType,omitempty"`
}

const (
	packedRSA byte = iota + 1
	packedEd25519
)

func (k hardcodedKey) pack() ([]byte, error) {
	if k.KeyID < 0 || k.KeyID > math.MaxUint16 {
		return nil, fmt.Errorf("key ID %d does not fit in 16 bits", k.KeyID)
	}
	data, err := base64.StdEncoding.DecodeString(k.KeyData)
	if err != nil {
		return nil, fmt.Errorf("decode key %d: %w", k.KeyID, err)
	}
	if len(data) == 0 || len(data) > math.MaxUint16 {
		return nil, fmt.Errorf("invalid data length for key %d: %d", k.KeyID, len(data))
	}
	record := binary.LittleEndian.AppendUint16(nil, uint16(k.KeyID))
	// Legacy records have a one-byte length. Zero marks a typed record with a 16-bit length.
	switch k.KeyType {
	case "":
		if len(data) > math.MaxUint8 {
			return nil, fmt.Errorf("untyped key %d exceeds the legacy size limit", k.KeyID)
		}
		record = append(record, byte(len(data)))
	case "rsa":
		record = binary.LittleEndian.AppendUint16(append(record, 0, packedRSA), uint16(len(data)))
	case "ed25519":
		record = binary.LittleEndian.AppendUint16(append(record, 0, packedEd25519), uint16(len(data)))
	default:
		return nil, fmt.Errorf("unsupported key type %q for key %d", k.KeyType, k.KeyID)
	}
	return append(record, data...), nil
}

func packKeys(keys []hardcodedKey, useBase64 bool, limit int) ([][]byte, error) {
	encodedLen := func(n int) int {
		if useBase64 {
			return base64.StdEncoding.EncodedLen(n)
		}
		return n
	}
	var parts [][]byte
	var part []byte
	for _, key := range keys {
		record, err := key.pack()
		if err != nil {
			return nil, err
		}
		if limit > 0 {
			if encodedLen(len(record)) > limit {
				return nil, fmt.Errorf("key %d does not fit in the %d-byte limit", key.KeyID, limit)
			}
			if encodedLen(len(part)+len(record)) > limit {
				parts = append(parts, part)
				part = nil
			}
		}
		part = append(part, record...)
	}
	parts = append(parts, part)
	if useBase64 {
		for i, part := range parts {
			parts[i] = base64.StdEncoding.AppendEncode(nil, part)
		}
	}
	return parts, nil
}

func unpackKeys(data []byte) ([]hardcodedKey, error) {
	var keys []hardcodedKey
	for len(data) > 0 {
		if len(data) < 3 {
			return nil, io.ErrUnexpectedEOF
		}
		id := int(binary.LittleEndian.Uint16(data))
		size := int(data[2])
		data = data[3:]
		var keyType string
		if size == 0 {
			if len(data) < 3 {
				return nil, io.ErrUnexpectedEOF
			}
			switch data[0] {
			case packedRSA:
				keyType = "rsa"
			case packedEd25519:
				keyType = "ed25519"
			default:
				return nil, fmt.Errorf("unsupported packed key type %d for key %d", data[0], id)
			}
			size = int(binary.LittleEndian.Uint16(data[1:]))
			data = data[3:]
		}
		if size == 0 || size > len(data) {
			return nil, fmt.Errorf("invalid packed data length %d for key %d", size, id)
		}
		keys = append(keys, hardcodedKey{
			KeyID:   id,
			KeyData: base64.StdEncoding.EncodeToString(data[:size]),
			KeyType: keyType,
		})
		data = data[size:]
	}
	return keys, nil
}

func handleWrite(filePath, outDir string, useBase64 bool, limit int) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	var keys []hardcodedKey
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	parts, err := packKeys(keys, useBase64, limit)
	if err != nil {
		return err
	}
	if outDir == "" {
		_, err := os.Stdout.Write(parts[0])
		return err
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("the output directory must be empty")
	}
	for i, part := range parts {
		path := filepath.Join(outDir, fmt.Sprintf("part-%02d", i+1))
		if err := os.WriteFile(path, part, 0600); err != nil {
			return err
		}
	}
	return nil
}

func handleRead(useBase64 bool) error {
	var input io.Reader = os.Stdin
	if useBase64 {
		input = base64.NewDecoder(base64.StdEncoding, input)
	}
	data, err := io.ReadAll(input)
	if err != nil {
		return err
	}
	keys, err := unpackKeys(data)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(keys)
}

func main() {
	mode := flag.String("mode", "", "Mode of operation: read or write")
	filePath := flag.String("file", "", "Path to the JSON file (for write mode)")
	useBase64 := flag.Bool("base64", false, "Use base64 encoding for input/output")
	limit := flag.Int("max-bytes", 0, "Maximum output bytes per part, including base64 encoding")
	outDir := flag.String("out-dir", "", "Existing empty directory for split output")
	flag.Parse()

	var err error
	switch *mode {
	case "write":
		if *filePath == "" {
			log.Fatal("-file is required in write mode")
		}
		if *limit < 0 || (*limit > 0) != (*outDir != "") {
			log.Fatal("split output requires a positive -max-bytes and -out-dir")
		}
		err = handleWrite(*filePath, *outDir, *useBase64, *limit)
	case "read":
		if *filePath != "" || *limit != 0 || *outDir != "" {
			log.Fatal("-file, -max-bytes and -out-dir are only used in write mode")
		}
		err = handleRead(*useBase64)
	default:
		log.Fatal("invalid mode: use 'read' or 'write'")
	}
	if err != nil {
		log.Fatal(err)
	}
}
