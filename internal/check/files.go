package check

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/kinryulabs/undisaster/internal/dated"
	"github.com/kinryulabs/undisaster/internal/model"
)

func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

var archiveName = regexp.MustCompile(`(?i)\.(tar|tgz|tbz2|txz|tzst|zip|7z|tar\.[a-z0-9]+)$`)

func files(ctx context.Context, env *model.Env, c model.Check) verdict {
	start, named, err := ResolveDated(env.Root, c.Path)
	if err != nil {
		return missingPath(env.Root, c.Path, err)
	}
	if c.SHA256 != "" {
		if info, err := os.Lstat(start); err == nil && env.OnlyListed(info) {
			return unproven("%s was not in the sample, so its checksum is not known.", show(c.Path))
		}
		if v := sameSum(ctx, start, c); v.status != model.Pass {
			return v
		}
	}
	needTime := c.Newest > 0
	if needTime && env.Snapshot.Time.IsZero() {
		return unproven("The time of the backup is not known, so the age of the files cannot be judged.")
	}
	if needTime && !named.IsZero() && env.Snapshot.Time.Sub(dated.Latest(named)) > c.Newest.D() {
		return unproven("The newest has the date %s in its name, long before the backup; the limit is %s. Its file date may be newer, as old files get when they are copied again and again. If the date means something else, name the file without *.",
			named.Format("2 Jan 2006"), span(c.Newest.D()))
	}
	// The app may already be running on this copy and writing to it. A file changed
	// after the snapshot cannot show how recent the backup is.
	latest := env.Snapshot.Time.Add(2 * time.Second)

	var n, bytes, archives, unreadable, changedSince int64
	var newest time.Time
	err = filepath.WalkDir(start, func(_ string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if !notThere(bare(err)) { // the running app may delete files meanwhile
				unreadable++
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if !notThere(bare(err)) {
				unreadable++
			}
			return nil
		}
		n++
		if archiveName.MatchString(d.Name()) {
			archives++
		}
		bytes += info.Size()
		if m := info.ModTime(); needTime && m.After(latest) {
			changedSince++
		} else if m.After(newest) {
			newest = m
		}
		return nil
	})
	if err != nil {
		return unproven("The files in %s could not be counted.", show(c.Path))
	}

	have := plural(n, "file", "files") + ", " + size(bytes)
	unopened := ""
	if n == archives {
		unopened = " They are archives, which this check does not open. To test what is in them, use a source of type archive."
	}
	short := func(format string, a ...any) verdict {
		if unreadable > 0 {
			return unproven("Some folders in %s could not be read, so its files could not be fully checked.", show(c.Path))
		}
		return fail(format, a...)
	}
	if n == 0 {
		return short("There are no files in %s. If it normally sits on another disk, that disk may not have been there when the backup ran.", show(c.Path))
	}
	if n < int64(c.MinFiles) {
		return short("%s holds %s; at least %s expected.", show(c.Path), plural(n, "file", "files"), plural(int64(c.MinFiles), "was", "were"))
	}
	if bytes == 0 {
		return short("%s holds only empty files.", show(c.Path))
	}
	if bytes < c.MinBytes {
		return short("%s holds %s; at least %s was expected.", show(c.Path), size(bytes), size(c.MinBytes))
	}
	if !needTime {
		return pass("Found %s.%s", have, unopened)
	}
	age := env.Snapshot.Time.Sub(newest)
	switch {
	case !newest.IsZero() && age <= c.Newest.D():
		return pass("Found %s; the newest was changed %s before the backup.%s", have, span(max(age, 0)), unopened)
	case changedSince > 0 && len(env.Containers) == 0:
		return unproven("The only recent files in %s have a later date than the backup, so its age cannot be judged. If the command in the source does not keep the files' dates, switch this check off with an empty value: dump_age or newest, by the recipe. If the source has dated_by, name the file that the backup job writes last.", show(c.Path))
	case changedSince > 0:
		return unproven("The only recent files in %s were changed after the backup was made, probably by the app during this drill, so its age cannot be judged.", show(c.Path))
	}
	return short("The newest file in %s was changed %s before the backup; the limit is %s.", show(c.Path), span(age), span(c.Newest.D()))
}

// sameSum compares one file, which the user knows never changes, with its checksum.
func sameSum(ctx context.Context, file string, c model.Check) verdict {
	f, err := OpenFile(file)
	if err != nil {
		return unproven("%s could not be read as a file, so its checksum is not known.", show(c.Path))
	}
	defer f.Close()
	h := sha256.New()
	for {
		if ctx.Err() != nil {
			return unproven("The drill was stopped during this check.")
		}
		if _, err := io.CopyN(h, f, 64<<20); err == io.EOF {
			break
		} else if err != nil {
			return unproven("%s could not be read to its end.", show(c.Path))
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != c.SHA256 {
		return fail("%s is not the file it should be: its content has changed. It may be damaged, or somebody may have tampered with the files.", show(c.Path))
	}
	return pass("The checksum is right.")
}
