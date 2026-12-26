package check

import (
	"context"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/kinryulabs/restoredrill/internal/model"
)

const maxExamples = 3

// filesMatch finds backups in which the database and the files disagree, for example
// because one was saved hours after the other or a folder was left out. The query may
// return the size in bytes as a second column, which also finds files that were cut off.
func filesMatch(ctx context.Context, env *model.Env, c model.Check) verdict {
	if strings.TrimSpace(c.Query) == "" {
		return unproven("The recipe does not give a query that lists the files.")
	}
	folder := c.Root
	if folder == "" {
		folder = "."
	}
	base, baseErr := resolveRel(env.Root, folder)
	if baseErr != nil && !notThere(baseErr) {
		return missingPath(folder, baseErr)
	}
	m := matcher{tree: tree(env.Root), base: base, noBase: baseErr != nil, strip: c.StripPrefix, dirs: map[string]folderAt{}}

	var listed, missing, wrong, unreadable int64
	var examples, wrongExamples []string
	var sizeErr error
	each := func(v value) bool {
		if listed++; listed%1024 == 0 && ctx.Err() != nil {
			return false
		}
		size := int64(-1)
		if v.size != "" {
			if size, sizeErr = strconv.ParseInt(v.size, 10, 64); sizeErr != nil {
				sizeErr = errBadSize
				return false
			}
		}
		switch info, err := m.find(v.text); {
		case err == nil:
			if size >= 0 && (!info.Mode().IsRegular() || info.Size() != size) {
				if wrong++; len(wrongExamples) < maxExamples {
					wrongExamples = append(wrongExamples, show(v.text))
				}
			}
		case notThere(err):
			if missing++; len(examples) < maxExamples {
				examples = append(examples, show(v.text))
			}
		default:
			unreadable++
		}
		return true
	}
	if c.Service != "" {
		if err := queryService(ctx, env, c.Service, c.Query, true, each); err != nil {
			return queryFailed(ctx, env, c.Service, err)
		}
	} else {
		db, done, err := openSQLite(ctx, env, c.Path)
		if err != nil {
			return sqliteFailed(ctx, env, err)
		}
		defer done()
		if err := eachRow(ctx, db, c.Query, true, each); err != nil {
			return sqliteFailed(ctx, env, err)
		}
	}
	if ctx.Err() != nil {
		return unproven("The drill was stopped during this check.")
	}
	if sizeErr != nil {
		return queryFailed(ctx, env, c.Service, sizeErr)
	}

	least := int64(1)
	if c.Min != nil {
		least = *c.Min
	}
	files := plural(listed, "file", "files")
	switch {
	case listed == 0 && least > 0:
		return fail("The database lists no files at all.")
	case listed < least:
		return fail("The database lists %s; at least %s expected.", files, plural(least, "was", "were"))
	case listed == 0:
		return pass("The database lists no files, which the recipe allows.")
	}

	of := " of " + files + " the database lists "
	var bad, all []string // without and with examples
	if missing > 0 {
		s := count(missing) + of + verb(missing, "is", "are") + " missing"
		bad, all = append(bad, s), append(all, s+such(missing, examples))
	}
	if wrong > 0 {
		s := count(wrong) + of + verb(wrong, "has", "have") + " the wrong size, so the content may be cut off"
		bad, all = append(bad, s), append(all, s+such(wrong, wrongExamples))
	}
	switch {
	case missing+wrong > int64(c.MaxMissing):
		if baseErr != nil {
			return fail("The folder %s is not in the backup, and the database lists %s in it.", show(folder), files)
		}
		return fail("%s.", strings.Join(all, ". "))
	case unreadable > 0:
		return unproven("%s of %s the database lists could not be looked up, because restoredrill may not read their folders.", count(unreadable), files)
	case missing+wrong > 0:
		return pass("%s, within the %s the recipe allows.", strings.Join(bad, ", and "), count(int64(c.MaxMissing)))
	case listed == 1:
		return pass("The 1 file the database lists is in the backup.")
	}
	return pass("All %s the database lists are in the backup.", files)
}

func verb(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func such(n int64, examples []string) string {
	list := strings.Join(examples, ", ")
	if int64(len(examples)) == n {
		return ": " + list
	}
	return ", such as " + list
}

// matcher looks up many paths quickly by remembering folders it has resolved.
type matcher struct {
	tree   tree
	base   string
	noBase bool
	strip  string
	dirs   map[string]folderAt
}

type folderAt struct {
	real string
	err  error
}

const maxFolders = 100_000 // bounds memory

func (m *matcher) find(row string) (fs.FileInfo, error) {
	if m.noBase {
		return nil, fs.ErrNotExist
	}
	// A row may not climb out of the folder by itself. Links inside it may point
	// elsewhere in the restored tree, as they did on the live machine.
	rel, err := cleanRel(strings.TrimPrefix(row, m.strip))
	if err != nil {
		return nil, err
	}
	if rel == "" { // no name, so not a file
		return nil, fs.ErrNotExist
	}
	dir, name := path.Split(rel)
	at, ok := m.dirs[dir]
	if !ok {
		at.real, at.err = m.tree.follow(m.base, dir)
		if len(m.dirs) >= maxFolders {
			clear(m.dirs)
		}
		m.dirs[strings.Clone(dir)] = at
	}
	if at.err != nil {
		return nil, at.err
	}
	info, err := os.Lstat(m.tree.host(path.Join(at.real, name)))
	if err != nil {
		return nil, bare(err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		real, err := m.tree.follow(at.real, name)
		if err != nil {
			return nil, err
		}
		if info, err = os.Lstat(m.tree.host(real)); err != nil {
			return nil, bare(err)
		}
	}
	return info, nil
}
