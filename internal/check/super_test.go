package check

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestSuperJournalCannotDelete(t *testing.T) {
	env := newEnv(t)
	victim := filepath.Join(t.TempDir(), "precious")
	must(t, os.WriteFile(victim, []byte("x"), 0o600))
	db := makeDB(t, env, "db", "CREATE TABLE t(x)", "INSERT INTO t VALUES (1)")
	const magic = "\xd9\xd5\x05\xf9\x20\xa1\x63\xd7"
	var sum uint32
	for _, c := range []byte(victim) {
		sum += uint32(int32(int8(c)))
	}
	be := binary.BigEndian.AppendUint32
	j := []byte(magic)
	for _, n := range []uint32{0, 1, 2, 512, 4096} {
		j = be(j, n)
	}
	j = append(j, make([]byte, 512-len(j))...)
	j = append(be(j, 1), victim...)
	j = append(be(be(j, uint32(len(victim))), sum), magic...)
	must(t, os.WriteFile(db+"-journal", j, 0o600))
	res := run(env, model.Check{Type: "sqlite", Path: "db"})
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("a file outside the restored tree is gone: %v (%s: %s)", err, res.Status, res.Detail)
	}
	if res.Status != model.Error {
		t.Errorf("%s: %s", res.Status, res.Detail)
	}
}
