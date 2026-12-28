package discover

import (
	"fmt"
	"strings"
	"testing"

	"github.com/kinryulabs/undisaster/internal/source"
)

func TestJellyfin(t *testing.T) {
	database := func(folders, items []string) string {
		s := []string{"CREATE TABLE UserData (x)", "CREATE TABLE BaseItems (Id INTEGER PRIMARY KEY, Type TEXT, Path TEXT, IsFolder INT, IsVirtualItem INT, MediaType TEXT)",
			"INSERT INTO BaseItems (Type, IsFolder, IsVirtualItem) VALUES ('PLACEHOLDER', 0, 0)"}
		for _, f := range folders {
			s = append(s, fmt.Sprintf("INSERT INTO BaseItems (Type, Path, IsFolder, IsVirtualItem, MediaType) VALUES ('MediaBrowser.Controller.Entities.Folder', '%s', 1, 0, 'Unknown')", f))
		}
		for _, i := range items {
			s = append(s, fmt.Sprintf("INSERT INTO BaseItems (Type, Path, IsFolder, IsVirtualItem, MediaType) VALUES ('MediaBrowser.Controller.Entities.Movies.Movie', '%s', 0, 0, 'Video')", i))
		}
		return sqliteDB(t, s...)
	}
	films := []string{"/media/films/a/A.mkv", "/media/films/b/B.mkv"}
	both := append([]string{"/media/shows/x/1.mkv", "/media/shows/x/2.mkv"}, films...)
	app := func(db string, more ...string) tree {
		tr := tree{"j/config/system.xml": "x", "j/data/jellyfin.db": db, "j/root/default/Films/films.mblink": "x"}
		for _, m := range more {
			tr[m] = "xx"
		}
		return tr
	}
	const unproven = "it could not be proven which folder"
	for name, tc := range map[string]struct {
		tree          tree
		include, vars string
		says          string
	}{
		"one library":           {app(database([]string{"/media/films", "/media/films/a"}, films), "srv/video/a/A.mkv", "srv/video/b/B.mkv"), "/j /srv/video", "config=j media=srv/video media_path=/media/films", "restores all of /srv/video, 4 bytes"},
		"two in one folder":     {app(database([]string{"/media/films", "/media/shows"}, both), "srv/films/a/A.mkv", "srv/films/b/B.mkv", "srv/shows/x/1.mkv", "srv/shows/x/2.mkv", "srv/letters/a"), "/j /srv/films /srv/shows", "media=srv media_path=/media", "in no drill: /srv/letters (1 file"},
		"two in other places":   {app(database([]string{"/media/films", "/media/shows"}, both), "srv/films/a/A.mkv", "srv/films/b/B.mkv", "tv/x/1.mkv", "tv/x/2.mkv"), "/j", "media=", unproven},
		"not in the backup":     {app(database([]string{"/media/films"}, films), "srv/video/a/A.mkv"), "/j", "media=", unproven},
		"twice in the backup":   {app(database([]string{"/media/films"}, films), "a/a/A.mkv", "a/b/B.mkv", "b/a/A.mkv", "b/b/B.mkv"), "/j", "media=", unproven},
		"one film":              {app(database([]string{"/media/films"}, films[:1]), "srv/a/A.mkv"), "/j", "media=", unproven},
		"all still in the log":  {app(sqliteDB(t, "PRAGMA user_version = 1"), "srv/a/A.mkv"), "/j", "media=", "version: \"12.4\" # CHECK"},
		"outside the libraries": {app(database([]string{"/media/films"}, both), "srv/films/a/A.mkv", "srv/films/b/B.mkv"), "/j", "media=", unproven},
	} {
		t.Run(name, func(t *testing.T) {
			got, text := tc.tree.propose(t, true, 1<<20, "/")
			want(t, got, "jellyfin", "jellyfin", tc.include, strings.Fields(tc.vars)...)
			contains(t, text, tc.says)
		})
	}

	got, text := tree{"j/config/system.xml": "x", "j/data/jellyfin.db": sqliteDB(t, "CREATE TABLE Users (x)"), "j/data/library.db": "x"}.propose(t, true, 1<<20, "/")
	want(t, got, "jellyfin", "files", "/j")
	contains(t, text, "older than 10.11")
	got, text = tree{"j/system.xml": "x", "j/data/data/jellyfin.db": database(nil, nil)}.propose(t, true, 1<<20, "/")
	want(t, got, "jellyfin", "files", "/j/data")
	contains(t, text, "another layout")
	got, text = tree{"j/config/system.xml": "x", "j/config/.jellyfin-config": "x"}.propose(t, true, 1<<20, "/")
	want(t, got, "jellyfin", "jellyfin", "/j")
	contains(t, text, "/j/data/jellyfin.db is not in the backup, so this drill will fail")
	got, _ = tree{"x/config/system.xml": "x"}.propose(t, true, 0, "/x")
	want(t, got, "x", "files", "/x")
}

func TestPostgresFolderNamesItsRecipe(t *testing.T) {
	for _, known := range []bool{true, false} {
		s := NewScan(now, true, nil)
		s.Add(source.Entry{Path: "pg/data/global/pg_control", Type: "file", Size: 1})
		defaults := Defaults{}
		if known {
			defaults["postgres-data"] = map[string]string{}
		}
		_, notes := s.Propose([]string{"/"}, defaults)
		if text := strings.Join(notes, " "); strings.Contains(text, "recipe postgres-data, with data: pg/data.") != known {
			t.Errorf("%v: %s", known, text)
		}
	}
}
