package drill

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
)

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// library is a backup of 3,000 photos in 30 folders, plus what lies around them.
func library(t *testing.T) string {
	dir := t.TempDir()
	for i := range 3000 {
		write(t, dir, fmt.Sprintf("app/photos/%d/%d.jpg", i%30, i), "\xff\xd8\xff\xe0 photo "+fmt.Sprint(i))
	}
	write(t, dir, "app/photos/keys/a", "key")
	write(t, dir, "app/photos/empty", "")
	write(t, dir, "app/db.sql", "dump")
	write(t, dir, "app/photos-old/x", "x")
	write(t, dir, "other/deep/file", "y")
	if err := os.Symlink("/etc", filepath.Join(dir, "app/photos/link")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func sampleDrill(checks ...model.Check) model.Drill {
	if len(checks) == 0 {
		checks = []model.Check{{Name: "types", Type: "file_types", Path: "app"}, {Name: "count", Type: "files", Path: "app/photos", MinFiles: 3002}}
	}
	return model.Drill{Name: "photos", MaxAge: model.Duration(time.Hour), SampleBytes: 1e6, Loaded: &model.Recipe{Checks: checks,
		Sample: &model.Sampling{Paths: []string{"app/photos"}, Keep: []string{"keys"}}}}
}

func runSample(t *testing.T, dir string, d model.Drill) model.Result {
	t.Helper()
	src, err := source.New(model.SourceSpec{Type: "dir", Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	res := (&Runner{Source: src, WorkDir: work}).Run(context.Background(), d)
	assertEmpty(t, work)
	return res
}

func TestSample(t *testing.T) {
	res := runSample(t, library(t), sampleDrill())
	if res.Status != model.Pass || res.UnopenedFiles != 2001 || res.RestoredFiles != 1000+4 {
		t.Fatalf("%+v", res)
	}
	if !strings.Contains(res.Summary, "2001 of its") {
		t.Error(res.Summary)
	}
}

func TestSmallBackupIsRestoredInFull(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "app/photos/a.jpg", "\xff\xd8\xff\xe0")
	if res := runSample(t, dir, sampleDrill(model.Check{Type: "files", Path: "app/photos", MinFiles: 1})); res.Status != model.Pass || res.UnopenedFiles != 0 {
		t.Errorf("%+v", res)
	}
}

func TestSampleFindsDamage(t *testing.T) {
	dir := library(t)
	for i := range 90 { // 3 in 100
		write(t, dir, fmt.Sprintf("app/photos/%d/%d.jpg", i%30, i), "\x00\x02\xff scrambled")
	}
	if res := runSample(t, dir, sampleDrill()); res.Status != model.Fail || !strings.Contains(res.Summary, "ransomware") {
		t.Errorf("%+v", res)
	}
}

// What was not opened must never count as proof.
func TestUnopenedIsNoProof(t *testing.T) {
	dir := library(t)
	write(t, dir, "app/photos/huge.db", strings.Repeat("x", 1_000_001)) // larger than the sample
	for name, c := range map[string]model.Check{
		"checksum": {Type: "files", Path: "app/photos/huge.db", MinFiles: 1, SHA256: strings.Repeat("0", 64)},
		"database": {Type: "sqlite", Path: "app/photos/huge.db"},
	} {
		if res := runSample(t, dir, sampleDrill(c)); res.Status != model.Error || !strings.Contains(res.Summary, "not in the sample") {
			t.Errorf("%s: %+v", name, res)
		}
	}
	d := sampleDrill()
	d.Loaded.Services = []model.Service{{Name: "db", Load: &model.Load{Engine: "postgres", Dump: "app/photos/huge.db"}}}
	src, _ := source.New(model.SourceSpec{Type: "dir", Path: dir})
	if res := (&Runner{Source: src, WorkDir: t.TempDir(), Engine: &fakeEngine{}}).Run(context.Background(), d); res.Status != model.Error || !strings.Contains(res.Summary, "allows to sample") {
		t.Errorf("dump: %+v", res)
	}
}

// evil lists a file below something that is restored as a link out of the folder.
type evil struct {
	source.Picker
	outside string
}

func (e evil) List(_ context.Context, _ model.Snapshot, each func(source.Entry) error) error {
	for i := range 1001 {
		if err := each(source.Entry{Path: fmt.Sprint("app/photos/", i), Type: "file", Size: 1}); err != nil {
			return err
		}
	}
	return each(source.Entry{Path: "app/photos/out/planted", Type: "file", Size: 2e6})
}

func (e evil) RestoreOnly(_ context.Context, _ model.Snapshot, dest string, _ []string) error {
	if err := os.MkdirAll(filepath.Join(dest, "app/photos"), 0o755); err != nil {
		return err
	}
	return os.Symlink(e.outside, filepath.Join(dest, "app/photos/out"))
}

func (evil) Latest(context.Context) (model.Snapshot, error) {
	return model.Snapshot{ID: "x", Time: time.Now()}, nil
}
func (evil) Size(context.Context, model.Snapshot) (int64, error)   { return 1, nil }
func (evil) Restore(context.Context, model.Snapshot, string) error { return nil }

func TestStandInsStayInside(t *testing.T) {
	e := evil{outside: t.TempDir()}
	res := (&Runner{Source: e, WorkDir: t.TempDir()}).Run(context.Background(), sampleDrill())
	if res.Status != model.Error {
		t.Errorf("%+v", res)
	}
	if got, _ := os.ReadDir(e.outside); len(got) > 0 {
		t.Error("a file was written outside the restored folder")
	}
}

func TestSampleKeepsEmptyAndReadOnlyFolders(t *testing.T) {
	dir := library(t)
	if err := os.Mkdir(filepath.Join(dir, "app/none"), 0o755); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "app/photos/3")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	d := sampleDrill(model.Check{Type: "files", Path: "app/photos/3", MinFiles: 100})
	d.Loaded.Sample.Paths = append(d.Loaded.Sample.Paths, "app/none")
	d.Loaded.Services = []model.Service{{Name: "app", Mounts: []model.Mount{{From: "app/none", To: "/none"}}, Ready: model.Probe{Exec: []string{"true"}}}}
	src, err := source.New(model.SourceSpec{Type: "dir", Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Cleanup(func() { _ = makeWritable(work) }) // the fake engine cannot
	if res := (&Runner{Source: src, WorkDir: work, Engine: &fakeEngine{}}).Run(context.Background(), d); strings.Contains(res.Summary, "does not contain") || strings.Contains(res.Summary, "permission") {
		t.Errorf("%+v", res)
	}
}

func TestSampleSaysWhatIsTooLarge(t *testing.T) {
	dir := library(t)
	for i := range 3 {
		write(t, dir, fmt.Sprintf("app/photos/huge%d.bin", i), strings.Repeat("x", 1_000_001))
	}
	res := runSample(t, dir, sampleDrill())
	if res.Status != model.Pass || !strings.Contains(fmt.Sprint(res.Checks), "3 are larger than sample allows") {
		t.Errorf("%+v", res)
	}
}

// changing loses files between the listing and the restore, as when rsync is running.
type changing struct {
	source.Picker
	model.Source
	dir string
}

func (c changing) RestoreOnly(ctx context.Context, s model.Snapshot, dest string, paths []string) error {
	if err := os.RemoveAll(filepath.Join(c.dir, "app/photos/7")); err != nil {
		return err
	}
	return c.Picker.RestoreOnly(ctx, s, dest, paths)
}

func TestBackupThatChangesIsNotBlamed(t *testing.T) {
	dir := library(t)
	src, err := source.New(model.SourceSpec{Type: "dir", Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	res := (&Runner{Source: changing{src.(source.Picker), src, dir}, WorkDir: t.TempDir()}).Run(context.Background(), sampleDrill())
	if res.Status != model.Error || !strings.Contains(res.Summary, "changed while") {
		t.Errorf("%+v", res)
	}
}

// Photos that are gone are the backup's fault, not that of the sample's size.
func TestSampleOfNothing(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "app/db.sql", "x")
	for i := range 1100 {
		write(t, dir, fmt.Sprintf("app/photos/%d.jpg", i), "")
	}
	res := runSample(t, dir, sampleDrill(model.Check{Type: "files", Path: "app/photos", MinBytes: 1}))
	if res.Status != model.Fail {
		t.Errorf("%+v", res)
	}
	if n, _ := held(&res); n != 1101 {
		t.Errorf("%d files held", n)
	}
}

// One damaged file that was found must not vanish because the next drill picks others.
func TestSampleFindsTheSameDamageAgain(t *testing.T) {
	dir := library(t)
	write(t, dir, "app/photos/7/7.jpg", "\x00\x02\xff scrambled")
	d := sampleDrill(model.Check{Type: "file_types", Path: "app"})
	src, err := source.New(model.SourceSpec{Type: "dir", Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	run := func(seed int64) model.Result {
		return (&Runner{Source: src, WorkDir: t.TempDir(), Seed: seed}).Run(context.Background(), d)
	}
	for range 60 {
		if res := run(0); res.Status == model.Fail {
			for i := range 20 { // some more come in
				write(t, dir, fmt.Sprintf("app/photos/new/%d.jpg", i), "\xff\xd8\xff\xe0")
			}
			if again := run(res.SampleSeed); again.Status != model.Fail {
				t.Errorf("%+v", again)
			}
			return
		}
	}
	t.Error("never found")
}

type brokenPicker struct {
	model.Source
	picker source.Picker
}

func (b brokenPicker) List(ctx context.Context, s model.Snapshot, each func(source.Entry) error) error {
	return b.picker.List(ctx, s, each)
}

func (brokenPicker) RestoreOnly(context.Context, model.Snapshot, string, []string) error {
	return fmt.Errorf("a blob: %w", source.ErrDamaged)
}

// Nor may damage vanish that already stopped the restore.
func TestSampleKeepsItsSeedWhenTheRestoreFails(t *testing.T) {
	src, err := source.New(model.SourceSpec{Type: "dir", Path: library(t)})
	if err != nil {
		t.Fatal(err)
	}
	res := (&Runner{Source: brokenPicker{src, src.(source.Picker)}, WorkDir: t.TempDir()}).Run(context.Background(), sampleDrill())
	if res.Status == model.Pass || res.SampleSeed == 0 {
		t.Errorf("%+v", res)
	}
}

func TestSampleNumbers(t *testing.T) {
	a, b := sampling{seed: 7, roots: []string{"/snap/1/photos"}}, sampling{seed: 7, roots: []string{"/snap/2/photos"}}
	if a.number("snap/1/photos/x.jpg") != b.number("snap/2/photos/x.jpg") {
		t.Error("the folder that was backed up has another name")
	}
	if a.number("1/photos/x.jpg") != b.number("2/photos/x.jpg") {
		t.Error("a relative path was backed up")
	}
	if a.number("daily.0/x.jpg") == a.number("daily.1/x.jpg") {
		t.Error("two copies are picked together")
	}
}
