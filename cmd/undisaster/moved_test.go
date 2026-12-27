package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kinryulabs/undisaster/internal/engine"
	"github.com/kinryulabs/undisaster/internal/model"
)

func TestCleanFollowsAMovedWorkFolder(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "a", "b", "old")
	left := filepath.Join(old, "0123456789ab")
	other := filepath.Join(old, "not-ours")
	for _, d := range []string{left, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(left, engine.MarkerFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "") // no container engine
	cfg := &model.Config{StateDir: filepath.Join(dir, "state"), WorkDir: old}
	if err := cleanMoved(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	cfg.WorkDir = filepath.Join(dir, "a", "b", "new")
	// Files without an engine to ask about containers: kept, and said so.
	if err := cleanMoved(context.Background(), cfg); err == nil {
		t.Error("nothing said about the restored data in the earlier folder")
	}
	if _, err := os.Stat(left); err != nil {
		t.Error("deleted although a container could still be using it")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("deleted a folder that is not a drill's")
	}
}
