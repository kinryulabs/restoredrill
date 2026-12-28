package drill

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A dump is unpacked from whatever the backup holds: it must neither crash nor grow
// beyond the limit.
func FuzzUnpack(f *testing.F) {
	f.Add([]byte("-- PostgreSQL database dump\n-- PostgreSQL database dump complete\n"))
	f.Add([]byte("PGDMP\x01\x0e\x00\x04\x08\x01\x01\x00\x00\x00\x00"))
	f.Add([]byte(gz("-- MySQL dump 10.13\n-- Dump completed on 2026-05-10 12:00:00\n")))
	f.Add([]byte("BZh91AY&SY"))
	dir := f.TempDir()
	const limit = 1 << 20
	f.Fuzz(func(t *testing.T, data []byte) {
		src, dst := filepath.Join(dir, "dump"), filepath.Join(dir, "out")
		if err := os.WriteFile(src, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = unpack(context.Background(), src, dst, limit)
		if info, err := os.Stat(dst); err == nil && info.Size() > limit+1<<16 {
			t.Errorf("grew to %d", info.Size())
		}
		os.Remove(dst)
		if err := judgeLoad(string(data), "17", func(map[int]bool) (map[int]bool, error) { return nil, nil }); err == nil {
			_ = productOf(string(data))
		}
	})
}
