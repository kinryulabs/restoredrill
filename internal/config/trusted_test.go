package config

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestTrusted(t *testing.T) {
	file := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	me := strconv.Itoa(os.Getuid())
	if err := trusted(file, 1000, ""); err != nil {
		t.Errorf("an ordinary user: %v", err)
	}
	if err := trusted(file, 0, me); err != nil {
		t.Errorf("root through sudo, own file: %v", err)
	}
	if os.Getuid() != 0 && trusted(file, 0, "") == nil {
		t.Error("root accepted another user's file")
	}
	if err := os.Chmod(file, 0o666); err != nil {
		t.Fatal(err)
	}
	if trusted(file, 0, me) == nil {
		t.Error("root accepted a file that everybody can write")
	}
}
