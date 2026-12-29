package check

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestFileTypes(t *testing.T) {
	random := make([]byte, 4096)
	_, _ = rand.Read(random)
	random[0] = 0x9e // no known mark, and not text
	jpg := append([]byte("\xff\xd8\xff\xe0"), random...)
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		max   int64
		want  model.Status
	}{
		{"good", map[string][]byte{"a.jpg": jpg, "b.txt": random, "c.pdf": []byte("%PDF-1.7 x")}, 0, model.Pass},
		{"a misnamed picture is fine", map[string][]byte{"a.jpg": []byte("\x89PNG\r\n\x1a\n")}, 0, model.Pass},
		{"a saved web page is fine", map[string][]byte{"a.jpg": []byte("<html>é")}, 0, model.Pass},
		{"encrypted", map[string][]byte{"a.jpg": jpg, "b.JPG": random}, 0, model.Fail},
		{"encrypted and renamed", map[string][]byte{"a.jpg.lockbit": random}, 0, model.Fail},
		{"parts of a split file", map[string][]byte{"a.7z.001": []byte("7z\xbc\xaf"), "a.7z.002": random, "a.7z.003": random,
			"b.tgz.part_aa": []byte("\x1f\x8b"), "b.tgz.part_ab": random, "c.zip.aaa": []byte("PK"), "c.zip.aab": random, "d.jpg.par2": random}, 0, model.Pass},
		{"encrypted and renamed with a number", map[string][]byte{"a.jpg.725": random}, 0, model.Fail},
		{"notes of music programs, and rclone", map[string][]byte{"a.wav": []byte("RF64"), "a.wav.asd": random, "p.jpg.bin": []byte("RCLONE\x00\x00")}, 0, model.Pass},
		{"encrypted on purpose", map[string][]byte{"a.pdf.gpg": random, "b.zip.age": random}, 0, model.Pass},
		{"notes of Office while a file is open", map[string][]byte{"~$a.docx": random}, 0, model.Pass},
		{"unusual, but real", map[string][]byte{"a.tgz": append(make([]byte, 257), "ustar"...), "b.mp4": append([]byte("\x00\x00\x00\x18styp"), random...),
			"c.jpg": append([]byte("\x00\x00\x00\x0cjP  "), random...), "d.mp4": bytes.Repeat(append([]byte("G"), random[:187]...), 4)}, 0, model.Pass},
		{"zeros", map[string][]byte{"a.png": make([]byte, 4096)}, 0, model.Fail},
		{"empty", map[string][]byte{"a.png": nil}, 0, model.Fail},
		{"within the limit", map[string][]byte{"a.jpg": jpg, "b.jpg": jpg, "c.jpg": random}, 50, model.Pass},
		{"over the limit", map[string][]byte{"a.jpg": jpg, "c.jpg": random, "d.jpg": random}, 50, model.Fail},
		{"nothing to judge", map[string][]byte{"a.txt": random}, 0, model.Pass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for n, b := range tc.files {
				if err := os.WriteFile(filepath.Join(root, n), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got := Run(context.Background(), &model.Env{Root: root}, model.Check{Type: "file_types", Path: ".", MaxDamaged: tc.max})
			if got.Status != tc.want {
				t.Fatalf("got %s: %s", got.Status, got.Detail)
			}
			if got.Status == model.Fail && !strings.Contains(got.Detail, "not hold what the name says") {
				t.Errorf("detail: %s", got.Detail)
			}
		})
	}
}

func TestFileSum(t *testing.T) {
	root := t.TempDir()
	body := bytes.Repeat([]byte("canary"), 1000)
	if err := os.WriteFile(filepath.Join(root, "canary"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	c := model.Check{Type: "files", Path: "canary", SHA256: hex.EncodeToString(sum[:])}
	if got := Run(context.Background(), &model.Env{Root: root}, c); got.Status != model.Pass {
		t.Errorf("right file: %s: %s", got.Status, got.Detail)
	}
	body[17] ^= 1
	if err := os.WriteFile(filepath.Join(root, "canary"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Run(context.Background(), &model.Env{Root: root}, c); got.Status != model.Fail {
		t.Errorf("changed file: %s: %s", got.Status, got.Detail)
	}
}

func TestErrorPagesInsteadOfFiles(t *testing.T) {
	env := newEnv(t)
	for i := range 10 {
		put(t, env, fmt.Sprintf("p/%d.jpg", i), "\xff\xd8\xff photo", snapTime)
	}
	c := model.Check{Type: "file_types", Path: "p"}
	page := func(i int) {
		put(t, env, fmt.Sprintf("p/%d.jpg", i), "\n<HTML><title>502 Bad Gateway</title>", snapTime)
	}
	page(0)
	page(1)
	want(t, run(env, c), model.Pass, "")
	page(2)
	want(t, run(env, c), model.Fail, "error messages")

	env = newEnv(t)
	for i := range 12 {
		put(t, env, fmt.Sprintf("p/%d.xls", i), "<html><table>", snapTime)
		put(t, env, fmt.Sprintf("p/%d.jpg.html", i), "<!DOCTYPE html>", snapTime)
	}
	want(t, run(env, c), model.Pass, "")
}
