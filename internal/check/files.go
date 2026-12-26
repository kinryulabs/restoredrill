package check

import (
	"context"
	"io/fs"
	"net/url"
	"path/filepath"
	"time"

	"github.com/kinryulabs/restoredrill/internal/model"
)

func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func files(ctx context.Context, env *model.Env, c model.Check) verdict {
	start, err := Resolve(env.Root, c.Path)
	if err != nil {
		return missingPath(c.Path, err)
	}
	needTime := c.Newest > 0
	if needTime && env.Snapshot.Time.IsZero() {
		return unproven("The time of the backup is not known, so the age of the files cannot be judged.")
	}
	// The app may already be running on this copy and writing to it. A file changed
	// after the snapshot cannot show how recent the backup is.
	latest := env.Snapshot.Time.Add(2 * time.Second)

	var n, bytes, unreadable, changedSince int64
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
	short := func(format string, a ...any) verdict {
		if unreadable > 0 {
			return unproven("Some folders in %s could not be read, so its files could not be fully checked.", show(c.Path))
		}
		return fail(format, a...)
	}
	if n < int64(c.MinFiles) {
		return short("%s holds %s; at least %s expected.", show(c.Path), plural(n, "file", "files"), plural(int64(c.MinFiles), "was", "were"))
	}
	if bytes < c.MinBytes {
		return short("%s holds %s; at least %s was expected.", show(c.Path), size(bytes), size(c.MinBytes))
	}
	if !needTime {
		if n == 0 {
			return pass("%s is there, but there are no files in it.", show(c.Path))
		}
		return pass("Found %s.", have)
	}
	age := env.Snapshot.Time.Sub(newest)
	switch {
	case !newest.IsZero() && age <= c.Newest.D():
		return pass("Found %s; the newest was changed %s before the backup.", have, span(max(age, 0)))
	case changedSince > 0:
		return unproven("The only recent files in %s were changed after the backup was made, probably by the app during this drill, so its age cannot be judged.", show(c.Path))
	case newest.IsZero():
		return short("There are no files in %s.", show(c.Path))
	}
	return short("The newest file in %s was changed %s before the backup; the limit is %s.", show(c.Path), span(age), span(c.Newest.D()))
}
