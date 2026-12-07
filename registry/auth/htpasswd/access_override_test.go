package htpasswd

import (
	"path/filepath"
	"testing"
)

func TestNewAccessControllerInvalidOverrideDummyHashType(t *testing.T) {
	htpasswdPath := filepath.Join(t.TempDir(), "htpasswd")
	_, err := newAccessController(map[string]any{
		"realm":             "test-realm",
		"path":              htpasswdPath,
		"overrideDummyHash": "not-a-byte-slice",
	})
	if err == nil {
		t.Fatal("expected error when overrideDummyHash is not []byte, got nil")
	}
}
