package wireguard

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
)

// resolveKey keeps ordinary profiles compatible and validates opt-in key files.
func resolveKey(value, path string, readFile func(string) ([]byte, error)) (string, error) {
	if path == "" {
		return value, nil
	}
	if value != "" {
		return "", errors.New("inline key and key path are mutually exclusive")
	}
	content, err := readFile(path)
	if err != nil {
		return "", err
	}
	defer clear(content)

	key := strings.TrimSpace(string(content))
	decoded, err := base64.StdEncoding.Strict().DecodeString(key)
	defer clear(decoded)
	var zero [32]byte
	if err != nil || len(decoded) != len(zero) || bytes.Equal(decoded, zero[:]) ||
		base64.StdEncoding.EncodeToString(decoded) != key {
		return "", errors.New("key file must contain one nonzero 32-byte WireGuard key in base64")
	}
	return key, nil
}
