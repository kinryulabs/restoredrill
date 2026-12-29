package check

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/kinryulabs/undisaster/internal/model"
)

// typed lists endings of files that always begin with one of the marks below.
var typed = func() map[string]bool {
	m := map[string]bool{}
	for _, e := range strings.Fields(`jpg jpeg png gif webp heic heif avif tif tiff bmp psd
		pdf docx xlsx pptx odt ods odp epub doc xls ppt
		zip gz tgz bz2 xz zst 7z rar
		mp4 m4v mov m4a mkv webm avi mp3 flac ogg opus wav
		sqlite sqlite3`) {
		m[e] = true
	}
	return m
}()

// wrapped lists endings added by programs that encrypt files on purpose.
var wrapped = map[string]bool{"gpg": true, "pgp": true, "asc": true, "age": true, "enc": true, "aes": true, "crypt": true, "crypt8": true, "crypt12": true, "crypt14": true, "crypt15": true, "p7m": true, "kdbx": true}

// plain lists endings of files that say something about the one before the dot.
var plain = map[string]bool{"html": true, "htm": true, "json": true, "xml": true, "xmp": true, "txt": true, "md": true, "yaml": true, "yml": true, "csv": true, "url": true, "webloc": true, "aae": true, "srt": true, "vtt": true, "sig": true, "par2": true, "asd": true, "reapeaks": true, "lnk": true, "torrent": true}

type mark struct {
	at   int
	text string
}

var marks = []mark{
	{0, "\xff\xd8\xff"}, {0, "\x89PNG"}, {0, "GIF8"}, {0, "RIFF"}, {0, "II*\x00"}, {0, "MM\x00*"}, {0, "II+\x00"}, {0, "MM\x00+"},
	{0, "BM"}, {0, "8BPS"}, {0, "PK"}, {0, "\xd0\xcf\x11\xe0"}, {0, "\x1f\x8b"}, {0, "BZh"}, {0, "\xfd7zXZ"}, {0, "\x28\xb5\x2f\xfd"},
	{0, "7z\xbc\xaf"}, {0, "Rar!"}, {0, "\x1aE\xdf\xa3"}, {0, "ID3"}, {0, "fLaC"}, {0, "OggS"}, {0, "SQLite format 3\x00"},
	{0, "\x00\x00\x01\xba"}, {0, "\x00\x00\x01\xb3"}, {0, "FORM"}, {0, "\xff\x0a"}, {0, "\x00\x00\x00\x0cJXL"},
	{4, "ftyp"}, {4, "moov"}, {4, "mdat"}, {4, "wide"}, {4, "free"}, {4, "skip"}, {4, "pnot"},
	// Nextcloud encrypts files itself when told to, under their own names.
	{0, "HBEGIN:"},
	{4, "styp"}, {257, "ustar"}, // a plain archive called .tgz
	{0, "\x00\x00\x00\x0cjP"},
	{0, "RF64"}, {0, "RCLONE\x00\x00"},
}

const headSize = 1024

// sound tells whether a file that starts with head can be a real one. It is lenient: a
// PNG called .jpg, or a saved error page, was like that on the live system too. What is
// left is what encryption, a failing disk and lost blocks leave behind.
func sound(head []byte) bool {
	for _, m := range marks {
		if len(head) >= m.at && bytes.HasPrefix(head[m.at:], []byte(m.text)) {
			return true
		}
	}
	if bytes.Contains(head, []byte("%PDF-")) {
		return true
	}
	if len(head) > 376 && head[0] == 0x47 && head[188] == 0x47 && head[376] == 0x47 { // video as sent by cameras and TV
		return true
	}
	if len(head) > 1 && head[0] == 0xff && head[1]&0xe0 == 0xe0 { // MP3 without a tag
		return true
	}
	return isText(head)
}

// isPage tells whether head is that of a web page, such as "502 Bad Gateway".
func isPage(head []byte) bool {
	head = bytes.ToLower(bytes.TrimSpace(bytes.TrimPrefix(head[:min(len(head), 100)], []byte("\ufeff"))))
	return bytes.HasPrefix(head, []byte("<!doctype html")) || bytes.HasPrefix(head, []byte("<html"))
}

func isText(head []byte) bool {
	// The last letter can be cut in two.
	for i := 0; i < utf8.UTFMax && len(head) > 0 && !utf8.Valid(head); i++ {
		head = head[:len(head)-1]
	}
	return len(head) > 0 && utf8.Valid(head) && !bytes.ContainsRune(head, 0)
}

// piece matches the endings of parts of a split file: photos.7z.002, home.tar.gz.partab.
var piece = regexp.MustCompile(`^(.*\.(?:part[-_]?)?)(?:(\d+)|([a-z]{2,3}))$`)

// laterPart tells whether p is a part of a split file, but not the first: only that one
// starts with a mark. Without the first one beside it, it is some other file.
func laterPart(p string) bool {
	m := piece.FindStringSubmatch(p)
	if m == nil {
		return false
	}
	firsts := []string{strings.Repeat("a", len(m[3]))}
	if n := len(m[2]); n > 0 {
		firsts = []string{strings.Repeat("0", n), strings.Repeat("0", n-1) + "1", "1"}
	}
	for _, first := range firsts {
		if m[1]+first == p {
			return false
		}
	}
	return slices.ContainsFunc(firsts, func(first string) bool {
		_, err := os.Lstat(m[1] + first)
		return err == nil
	})
}

// kind returns whether the name promises a certain content. Ransomware often adds an
// ending of its own, so for an unknown one the ending before it counts.
func kind(name string) bool {
	parts := strings.Split(strings.ToLower(name), ".")
	n := len(parts)
	if n < 2 || strings.HasPrefix(name, "._") || strings.HasPrefix(name, "~$") { // notes of macOS, ._photo.jpg, and of Office, ~$letter.docx
		return false
	}
	if typed[parts[n-1]] {
		return true
	}
	return n > 2 && !wrapped[parts[n-1]] && !plain[parts[n-1]] && typed[parts[n-2]]
}

func fileTypes(ctx context.Context, env *model.Env, c model.Check) verdict {
	start, err := Resolve(env.Root, c.Path)
	if err != nil {
		return missingPath(env.Root, c.Path, err)
	}
	var known, unopened, damaged, pages, unreadable int64
	var examples, pageExamples []string
	head := make([]byte, headSize)
	err = filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			unreadable++
			return nil
		}
		if !d.Type().IsRegular() || !kind(d.Name()) || laterPart(p) {
			return nil
		}
		if info, err := d.Info(); err == nil && env.OnlyListed(info) {
			unopened++
			return nil
		}
		f, err := OpenFile(p)
		if err != nil {
			unreadable++
			return nil
		}
		n, err := io.ReadFull(f, head)
		f.Close()
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			unreadable++
			return nil
		}
		known++
		if !sound(head[:n]) {
			if damaged++; len(examples) < maxExamples {
				rel, _ := filepath.Rel(env.Root, p)
				examples = append(examples, show(rel))
			}
		} else if ext := strings.ToLower(filepath.Ext(p)); ext != ".xls" && ext != ".doc" && isPage(head[:n]) { // many programs write those as HTML
			if pages++; len(pageExamples) < maxExamples {
				rel, _ := filepath.Rel(env.Root, p)
				pageExamples = append(pageExamples, show(rel))
			}
		}
		return nil
	})
	if err != nil {
		return unproven("The files in %s could not be read.", show(c.Path))
	}
	least := int64(0)
	if c.Min != nil {
		least = *c.Min
	}
	files := plural(known, "file of a known type", "files of known types, such as photos and documents,")
	switch {
	case damaged*100 > known*c.MaxDamaged:
		return fail("%s of %s in %s %s not hold what the name says%s. They may be damaged, empty, or encrypted by ransomware.",
			count(damaged), files, show(c.Path), verb(damaged, "does", "do"), such(damaged, examples))
	case pages > 2 && pages*5 > known && pages*100 > known*c.MaxDamaged: // one or two were like that on the live system too
		return fail("%s of %s in %s are web pages%s. The backup may hold a server's error messages instead of the files.", count(pages), files, show(c.Path), such(pages, pageExamples))
	case unreadable > 0:
		return unproven("%s in %s could not be read.", plural(unreadable, "file or folder", "files or folders"), show(c.Path))
	case known+unopened < least:
		return fail("%s holds %s of a known type, such as a photo or document; at least %s expected.", show(c.Path), plural(known+unopened, "file", "files"), plural(least, "was", "were"))
	case known == 0:
		return pass("There are no files in %s whose content can be judged by their name.", show(c.Path))
	case damaged > 0:
		return pass("%s of %s %s not hold what the name says, within the %d%% the recipe allows.", count(damaged), files, verb(damaged, "does", "do"), c.MaxDamaged)
	}
	return pass("Looked into %s of known types; none looks damaged or encrypted.", plural(known, "file", "files"))
}
