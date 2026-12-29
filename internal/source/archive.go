package source

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/dated"
	"github.com/kinryulabs/undisaster/internal/disk"
	"github.com/kinryulabs/undisaster/internal/model"
)

// archive reads the newest of the tar files that match a pattern.
type archive struct {
	pattern string
	older   time.Duration
	file    string
	info    fs.FileInfo
}

func (a *archive) Latest(context.Context) (model.Snapshot, error) {
	folder := a.pattern
	if wild := strings.IndexAny(folder, `*?[`); wild >= 0 {
		folder = folder[:wild]
	}
	if err := disk.Answers(filepath.Dir(folder)); err != nil {
		return model.Snapshot{}, err
	}
	matches, err := filepath.Glob(a.pattern)
	if err != nil {
		return model.Snapshot{}, fmt.Errorf("path %q is not a valid pattern", a.pattern)
	}
	// Dates in names count before file times, which a copy can change.
	var dates []time.Time
	if wild := strings.IndexAny(a.pattern, `*?[`); wild >= 0 && !dated.Fixed(a.pattern) {
		names := make([]string, len(matches))
		for i, m := range matches {
			names[i] = m[min(wild, len(m)):]
		}
		dates = dated.Times(names)
	}
	a.file, a.info = "", nil
	var at, date time.Time
	for i, m := range matches {
		info, err := os.Stat(m) // "latest" is often a link
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		made, named := info.ModTime(), time.Time{}
		if dates != nil {
			named = dates[i]
			if last := dated.Latest(named); last.Before(made) {
				made = last
			}
		}
		if oldEnough(made, a.older) && (a.info == nil || cmp.Or(named.Compare(date), info.ModTime().Compare(a.info.ModTime())) > 0) {
			a.file, a.info, at, date = m, info, made, named
		}
	}
	if a.info == nil {
		dir := filepath.Dir(a.pattern)
		if _, err := os.Stat(dir); err != nil && !strings.ContainsAny(dir, `*?[`) {
			return model.Snapshot{}, fmt.Errorf("the folder %s cannot be opened. If it is on another disk or a network share, check that it is mounted", dir)
		}
		if a.older > 0 {
			return model.Snapshot{}, explain(ErrNoSnapshot, "there is no archive at %s as old as older_than asks for", a.pattern)
		}
		return model.Snapshot{}, explain(ErrNoSnapshot, "there is no archive at %s", a.pattern)
	}
	snap := model.Snapshot{ID: filepath.Base(a.file), Time: at}
	if at.Before(a.info.ModTime()) {
		snap.Named, snap.FileTime = date, a.info.ModTime()
	}
	return snap, nil
}

// Size is that of the archive itself, which for a compressed one is less than needed.
func (a *archive) Size(context.Context, model.Snapshot) (int64, error) { return a.info.Size(), nil }

// StillWritten is how long a program that writes a file can pause between two parts of it.
const StillWritten = 5 * time.Minute

var (
	// tar and the programs it uses to decompress say it in these ways.
	brokenArchive = regexp.MustCompile(`(?i)unexpected eof|unexpected end of|not in \w+ format|does not look like a tar|crc error|premature|corrupt|invalid compressed|data integrity error|checksum|cannot be read|compressed data|trailing garbage|skipping to next header|decoding error|format not recognized`)
	noUnpacker    = regexp.MustCompile(`(\w+): Cannot exec`)
)

func (a *archive) Restore(ctx context.Context, _ model.Snapshot, dest string) error {
	if err := emptyDest(dest); err != nil {
		return err
	}
	bin, err := exec.LookPath("tar")
	if err != nil {
		return errors.New("tar is not installed, or not where it can be found")
	}
	file, err := filepath.Abs(a.file)
	if err != nil {
		return err
	}
	// GNU tar never writes outside the target: it strips a leading / and refuses "..",
	// and creates links that lead outside only at the end. --force-local: a colon in
	// the name does not mean another machine.
	env := append(os.Environ(), "LC_ALL=C", "TAR_OPTIONS=")
	args := []string{"--extract", "--block-number", "--force-local", "--file=" + file, "--directory=" + dest}
	switch start(file) {
	case "\x28\xb5\x2f\xfd": // else tar's own call refuses what was made with --long
		args = append(args, "--use-compress-program=zstd --long=31")
	case "\x04\x22\x4d\x18": // which tar does not recognise
		args = append(args, "--use-compress-program=lz4")
	}
	stdout, stderr, err := runTool(ctx, "", env, bin, args...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	now, statErr := os.Stat(a.file)
	if statErr != nil || now.Size() != a.info.Size() || !now.ModTime().Equal(a.info.ModTime()) {
		return errors.New("the archive changed while it was being read. Run the drill when no backup is being written")
	}
	if err == nil && !bytes.Contains(stdout, []byte("** End of File **")) {
		return a.rest(ctx, stdout)
	}
	if err == nil {
		// GNU tar says no more about an archive that stops between two files. A whole one
		// ends with empty blocks.
		if time.Since(a.info.ModTime()) < StillWritten {
			return errors.New("the archive stops before its end, but it was changed only a moment ago, so it may still be being written")
		}
		return explain(ErrDamaged, "the archive %s stops before its end, so files may be missing from it", filepath.Base(a.file))
	}
	short := shorten(stderr)
	switch {
	case strings.Contains(stderr, "BusyBox v"), strings.Contains(stderr, "unrecognized option"):
		return errors.New("the tar on this machine is not GNU tar, which this needs. On Alpine it is in the package tar")
	case strings.Contains(stderr, "No space left on device"):
		return errors.New("the disk is full")
	case strings.Contains(stderr, "Input/output error"):
		return errors.New("the disk with the archive or work_dir has read or write errors")
	case noUnpacker.MatchString(stderr):
		return fmt.Errorf("%s, which this archive is compressed with, is not installed", noUnpacker.FindStringSubmatch(stderr)[1])
	case strings.Contains(stderr, "Cannot mknod"):
		return errors.New("the archive holds device files, which only root can restore")
	case time.Since(a.info.ModTime()) < StillWritten:
		return fmt.Errorf("tar could not read the archive, but it was changed only a moment ago, so it may still be being written: %s", short)
	case isPart(a.file):
		return errors.New("the archive was split, and this is only one part of it. Put the parts together with a source of type command, such as: cat app.tar.gz.* | tar -xz")
	case !tarName.MatchString(filepath.Base(a.file)) && !startsArchive(a.file):
		return fmt.Errorf("%s is no tar archive. If it is encrypted or packed by another program, use a source of type command that opens it; if it only lies beside the archives, choose a path that leaves it out", filepath.Base(a.file))
	case brokenArchive.MatchString(stderr):
		return explain(ErrDamaged, "the archive %s is damaged or cut off: %s", filepath.Base(a.file), short)
	}
	return fmt.Errorf("tar could not unpack the archive: %s", short)
}

var endBlock = regexp.MustCompile(`block (\d+): \*\* Block of NULs \*\*`)

// rest looks at what lies behind the end of a plain archive, where tar stops reading. An
// archive whose last part was lost in a power cut seems to end where its zeros begin.
func (a *archive) rest(ctx context.Context, stdout []byte) error {
	// tar fills up its last record, of 10 KB if not told otherwise, and seldom of more than 4 MB.
	const padding, record = 1 << 16, 4 << 20
	m := endBlock.FindSubmatch(stdout)
	if m == nil {
		return nil
	}
	f, err := os.Open(a.file)
	if err != nil {
		return nil // tar has just read it
	}
	defer f.Close()
	head := make([]byte, 262)
	if _, err := io.ReadFull(f, head); err != nil || string(head[257:262]) != "ustar" {
		return nil // compressed, so the block says nothing about the file
	}
	block, _ := strconv.ParseInt(string(m[1]), 10, 64)
	end := block * 512
	behind := a.info.Size() - end
	if behind <= padding {
		return nil
	}
	if _, err := f.Seek(end, io.SeekStart); err != nil {
		return nil
	}
	buf := make([]byte, 1<<20)
	for ctx.Err() == nil {
		n, err := f.Read(buf)
		if len(bytes.Trim(buf[:n], "\x00")) > 0 {
			return fmt.Errorf("something follows after the end of the archive %s, perhaps a second one, and tar does not read it. Write each archive into a file of its own", filepath.Base(a.file))
		}
		if err == io.EOF {
			zeros := fmt.Sprintf("the last %s of the archive %s are only zeros", disk.Text(behind), filepath.Base(a.file))
			if time.Since(a.info.ModTime()) < StillWritten {
				return errors.New(zeros + ", but it was changed only a moment ago, so it may still be being written")
			}
			for r := int64(2 * padding); r <= record; r *= 2 {
				if behind <= r+1024 && a.info.Size()%r == 0 {
					return errors.New(zeros + ". That can be padding from a large --blocking-factor, or files lost in a power cut. Write the archive without that option")
				}
			}
			return explain(ErrDamaged, "%s, as after a power cut, so files may be missing from it", zeros)
		}
		if err != nil {
			return errors.New("the disk with the archive has read errors")
		}
	}
	return ctx.Err()
}

var partName = regexp.MustCompile(`^(.*\.)([a-z]{2,3}|\d{2,3})$`)

// isPart tells whether file is one of several parts of a split archive. Only the first
// part starts like an archive; if others do too, each is an archive of its own.
func isPart(file string) bool {
	m := partName.FindStringSubmatch(file)
	if m == nil {
		return false
	}
	n := len(m[2])
	letters, zeros := strings.Repeat("a", n-1), strings.Repeat("0", n-1)
	for _, names := range [][2]string{{letters + "a", letters + "b"}, {zeros + "0", zeros + "1"}, {zeros + "1", zeros + "2"}} {
		first, second := m[1]+names[0], m[1]+names[1]
		if _, err := os.Lstat(first); err != nil {
			continue
		}
		if file == first {
			_, err := os.Lstat(second)
			return err == nil && !startsArchive(second)
		}
		return !startsArchive(file)
	}
	return false
}

// tarName matches a name that promises an archive tar can open, perhaps with a date or a
// number behind it. What does not start like one then is damaged.
var tarName = regexp.MustCompile(`(?i)\.(?:tar|tgz|tbz2?|txz|tzst|taz)(?:[._-](?:gz|bz2|xz|zst|lz4|lz|lzma|z|\d[\d_.t:-]*))*$`)

func startsArchive(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 262)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	for _, mark := range []string{"\x1f\x8b", "\x28\xb5\x2f\xfd", "\xfd7zXZ", "BZh", "LZIP", "\x04\x22\x4d\x18"} {
		if bytes.HasPrefix(head, []byte(mark)) {
			return true
		}
	}
	return n == 262 && bytes.HasSuffix(head, []byte("ustar"))
}

// start returns the first four bytes of a file.
func start(file string) string {
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 4)
	n, _ := io.ReadFull(f, head)
	return string(head[:n])
}
