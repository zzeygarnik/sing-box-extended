package wireguard

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveKey(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	path := filepath.Join(t.TempDir(), "peer.key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fromFile, err := resolveKey("", path, os.ReadFile)
	if err != nil || fromFile != key {
		t.Fatal("valid AWG key file rejected")
	}
	inline, err := resolveKey(key, "", os.ReadFile)
	if err != nil || inline != key {
		t.Fatal("inline key changed")
	}
	if _, err := resolveKey(key, path, os.ReadFile); err == nil {
		t.Fatal("ambiguous key configuration accepted")
	}
	if _, err := resolveKey("", path+".missing", os.ReadFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing key file did not fail")
	}
}

func TestResolveKeyRejectsInvalidFiles(t *testing.T) {
	zero := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, contents := range []string{"", "nope", zero, "aGVsbG8=", zero[:7] + "\n" + zero[7:]} {
		_, err := resolveKey("", "/test.key", func(string) ([]byte, error) {
			return []byte(contents), nil
		})
		if err == nil {
			t.Fatal("invalid WireGuard key file accepted")
		}
	}
}
