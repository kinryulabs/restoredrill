package check

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/kinryulabs/undisaster/internal/model"
)

const maxExamples = 3

// filesMatch finds backups in which the database and the files disagree, for example
// because one was saved hours after the other or a folder was left out. The query may
// return the size in bytes as a second column, which also finds files that were cut off;
// ">=" in front of it allows more, as for files that the app encrypts.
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
		return missingPath(env.Root, folder, baseErr)
	}
	m := matcher{tree: tree(env.Root), base: base, noBase: baseErr != nil, strip: c.StripPrefix, dirs: map[string]folderAt{}}

	var folders, listed, missing, wrong, blank, empty, unreadable int64
	var examples, wrongExamples, blankExamples []string
	var sizeErr error
	each := func(v value) bool {
		if listed++; listed%1024 == 0 && ctx.Err() != nil {
			return false
		}
		if strings.HasSuffix(v.text, "/") {
			folders++
		}
		size := int64(-1)
		number, atLeast := strings.CutPrefix(v.size, ">=")
		if number != "" {
			if size, sizeErr = strconv.ParseInt(number, 10, 64); sizeErr != nil {
				sizeErr = errBadSize
				return false
			}
		}
		switch host, info, err := m.find(v.text); {
		case err == nil:
			if size >= 0 && (!info.Mode().IsRegular() || info.Size() < size || (!atLeast && info.Size() != size)) {
				if wrong++; len(wrongExamples) < maxExamples {
					wrongExamples = append(wrongExamples, show(v.text))
				}
			} else if size < 0 && info.Mode().IsRegular() && info.Size() == 0 {
				empty++
			} else if info.Mode().IsRegular() && info.Size() > 0 && !env.OnlyListed(info) {
				switch zeros, err := onlyZeros(ctx, host); {
				case err != nil:
					unreadable++
				case zeros:
					if blank++; len(blankExamples) < maxExamples {
						blankExamples = append(blankExamples, show(v.text))
					}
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

	if folders == listed {
		return unproven("The query lists only folders: its paths end in a slash.")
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
	if blank > 0 {
		s := count(blank) + of + verb(blank, "holds", "hold") + " only zeros, as after a power cut or on a failing disk"
		bad, all = append(bad, s), append(all, s+such(blank, blankExamples))
	}
	switch {
	case missing+wrong+blank > int64(c.MaxMissing), baseErr != nil && missing == listed:
		if baseErr != nil {
			note := ""
			if missing <= int64(c.MaxMissing) {
				note = " max_missing does not cover the loss of a whole folder. If nothing is left in it on the live server either, put an empty file there."
			}
			return fail("The folder %s is not in the backup, and the database lists %s in it.%s", show(folder), files, note)
		}
		return fail("%s.", strings.Join(all, ". "))
	case missing+wrong+blank == listed && listed > 1:
		return unproven("%s. The recipe allows %s, but if nothing is left, that proves nothing.", strings.Join(bad, ", and "), count(int64(c.MaxMissing)))
	case unreadable > 0:
		return unproven("%s of %s the database lists could not be looked up, because undisaster may not read them or their folders.", count(unreadable), files)
	case empty == listed && listed > 1:
		return fail("%s the database lists are in the backup, but all of them are empty.", files)
	case empty > 1 && empty > listed/2:
		return unproven("%s of %s the database lists are empty, as after a crash. If they are meant to be, this check does not suit the app.", count(empty), files)
	case missing+wrong+blank > 0:
		return pass("%s, within the %s the recipe allows.", strings.Join(bad, ", and "), count(int64(c.MaxMissing)))
	case listed == 1 && empty == 1:
		return pass("The 1 file the database lists is in the backup, but it is empty.")
	case listed == 1:
		return pass("The 1 file the database lists is in the backup.")
	}
	if empty > 0 {
		return pass("All %s the database lists are in the backup; %s empty.", files, count(empty)+" "+verb(empty, "is", "are"))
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

func (m *matcher) find(row string) (host string, info fs.FileInfo, err error) {
	if m.noBase {
		return "", nil, fs.ErrNotExist
	}
	// A row may not climb out of the folder by itself. Links inside it may point
	// elsewhere in the restored tree, as they did on the live machine.
	rel, err := cleanRel(strings.TrimPrefix(row, m.strip))
	if err != nil {
		return "", nil, err
	}
	if rel == "" { // no name, so not a file
		return "", nil, fs.ErrNotExist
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
		return "", nil, at.err
	}
	host = m.tree.host(path.Join(at.real, name))
	if info, err = os.Lstat(host); err != nil {
		return "", nil, bare(err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		real, err := m.tree.follow(at.real, name)
		if err != nil {
			return "", nil, err
		}
		host = m.tree.host(real)
		if info, err = os.Lstat(host); err != nil {
			return "", nil, bare(err)
		}
	}
	return host, info, nil
}

// onlyZeros reads up to the first byte that is not zero, which in nearly every file is
// the first one.
func onlyZeros(ctx context.Context, host string) (bool, error) {
	f, err := OpenFile(host)
	if err != nil {
		return false, err
	}
	defer f.Close()
	buf := make([]byte, 512)
	for {
		n, err := f.Read(buf)
		for _, b := range buf[:n] {
			if b != 0 {
				return false, nil
			}
		}
		if err == io.EOF {
			return true, nil
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return false, err
		}
		if len(buf) < 1<<20 {
			buf = make([]byte, 1<<20)
		}
	}
}
