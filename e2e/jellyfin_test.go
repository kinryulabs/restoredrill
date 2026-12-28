//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestJellyfin(t *testing.T) {
	l := newLab(t)
	l.asRoot("mkdir -p jellyfin films")
	auth := `MediaBrowser Client="e2e", Device="e2e", DeviceId="e2e", Version="1"`
	var app, url string
	serve := func(name string) {
		l.Helper()
		app = l.start(name, "--publish=127.0.0.1::8096", "--volume="+l.live+"/jellyfin:/config", "--volume="+l.live+"/films:/media/films",
			"docker.io/jellyfin/jellyfin:"+recipeDefault(t, "jellyfin", "version"))
		url = l.address(app, "8096")
		l.wait("jellyfin starts", func() error {
			out, err := request("GET", url+"/health", nil, nil)
			if err == nil && !strings.Contains(out, "Healthy") {
				err = fmt.Errorf("still starting: %s", out)
			}
			return err
		})
	}
	call := func(method, path string, body, into any) {
		l.Helper()
		data := []byte("{}")
		if body != nil {
			var err error
			data, err = json.Marshal(body)
			l.must(err)
		}
		out := l.request(method, url+path, map[string]string{"Authorization": auth, "Content-Type": "application/json"}, strings.NewReader(string(data)))
		if into != nil {
			l.must(json.Unmarshal([]byte(out), into))
		}
	}
	type item struct{ ID string }
	scan := func(films int) (found []item) {
		l.Helper()
		l.wait("the library is read", func() error {
			var list struct{ Items []item }
			call("GET", "/Items?recursive=true&includeItemTypes=Movie&fields=Path&imageTypes=Primary", nil, &list)
			if found = list.Items; len(found) != films {
				return fmt.Errorf("%d films with a poster, want %d", len(found), films)
			}
			return nil
		})
		return found
	}

	serve("jellyfin")
	for i, name := range []string{"Bread (2001)", "Soup é (2002)"} {
		l.sh("", "podman", "exec", app, "/usr/lib/jellyfin-ffmpeg/ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i",
			fmt.Sprintf("testsrc=duration=%d:size=320x240:rate=5", 20+i), "/media/films/"+name+".mp4")
	}
	call("GET", "/Startup/User", nil, nil)
	call("POST", "/Startup/User", map[string]string{"Name": "boss", "Password": fakePassword}, nil)
	call("POST", "/Startup/Complete", nil, nil)
	var login struct {
		AccessToken string
		User        item
	}
	call("POST", "/Users/AuthenticateByName", map[string]string{"Username": "boss", "Pw": fakePassword}, &login)
	auth += `, Token="` + login.AccessToken + `"`
	l.stop(app) // puts the log's content into the database
	l.backup("no-films", "--exclude="+l.live+"/films")
	serve("jellyfin-again")
	call("POST", "/Users/New", map[string]string{"Name": "someone", "Password": fakePassword}, nil)
	// Posters come from the films themselves; nothing is looked up on the internet.
	call("POST", "/Library/VirtualFolders?name=Films&collectionType=movies&refreshLibrary=true",
		map[string]any{"LibraryOptions": map[string]any{
			"PathInfos":   []any{map[string]string{"Path": "/media/films"}},
			"TypeOptions": []any{map[string]any{"Type": "Movie", "MetadataFetchers": []string{}, "ImageFetchers": []string{"Screen Grabber"}}}}}, nil)
	films := scan(2)
	call("POST", "/UserPlayedItems/"+films[0].ID+"?userId="+login.User.ID, nil, nil)
	time.Sleep(5 * time.Second) // it saves pictures a moment after it lists them
	l.backup("live")
	l.backup("log-left-out", "--exclude=jellyfin.db-wal", "--exclude=jellyfin.db-shm")
	l.stop(app)
	// The live server's own address and certificate must not matter to the drill.
	l.asRoot(`cat > jellyfin/config/network.xml <<'END'
<?xml version="1.0" encoding="utf-8"?>
<NetworkConfiguration>
  <BaseUrl>/films</BaseUrl>
  <EnableHttps>true</EnableHttps>
  <RequireHttps>true</RequireHttps>
  <CertificatePath>/certs/live.pfx</CertificatePath>
  <InternalHttpPort>8097</InternalHttpPort>
  <LocalNetworkAddresses><string>192.0.2.10</string></LocalNetworkAddresses>
</NetworkConfiguration>
END`)

	l.backup("healthy")
	l.backup("films-left-out", "--exclude="+l.live+"/films")
	l.backup("stale", "--time="+time.Now().AddDate(0, 0, 60).Format(time.DateTime))
	l.backup("database-left-out", "--exclude=jellyfin.db")
	l.backup("settings-left-out", "--exclude=system.xml")
	l.backup("libraries-left-out", "--exclude="+l.live+"/jellyfin/root")
	l.backup("pictures-left-out", "--exclude="+l.live+"/jellyfin/metadata")
	broken := func(tag, damage string) {
		l.asRoot("cp -a jellyfin good; cp -a films good-films; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good", "--exclude="+l.live+"/good-films")
		l.asRoot("rm -r jellyfin films; mv good jellyfin; mv good-films films")
	}
	const poster = `f=$(find jellyfin/metadata/library -name 'poster.jpg' | head -n 1); [ -f "$f" ]; `
	broken("one-picture-lost", poster+`rm "$f"`)
	broken("one-picture-cut-off", poster+`truncate -s $(($(wc -c < "$f") - 100)) "$f"`)
	broken("one-picture-scrambled", poster+`s=$(wc -c < "$f"); head -c $s /dev/urandom > "$f"`)
	broken("one-film-lost", "rm films/Bread*")
	broken("one-film-cut-off", "truncate -s 5000 films/Bread*")
	broken("database-overwritten", "dd if=/dev/zero of=jellyfin/data/jellyfin.db bs=4096 seek=12 count=20 conv=notrunc 2>/dev/null")
	broken("database-cut-off", "truncate -s $(($(wc -c < jellyfin/data/jellyfin.db) / 2)) jellyfin/data/jellyfin.db")
	broken("database-emptied", ": > jellyfin/data/jellyfin.db")

	run := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "jellyfin", want: want, says: says, vars: map[string]string{
			"config": "jellyfin", "media": "films", "media_path": "/media/films", "min_users": "2", "min_items": "2"}})
	}
	minimal := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "jellyfin", want: want, says: says, vars: map[string]string{"config": "jellyfin"}})
	}
	run("healthy", model.Pass, "Every film", "All 2 files")
	run("live", model.Pass, "Every film", "All 2 files")
	minimal("films-left-out", model.Pass, "Jellyfin shows its accounts")
	run("stale", model.Fail, "in use shortly before", "60 days")
	minimal("no-films", model.Fail, "libraries have films", "returned 0")
	minimal("log-left-out", model.Fail, "libraries have films", "returned 0")
	run("database-left-out", model.Fail, "does not contain", "jellyfin.db")
	run("settings-left-out", model.Fail, "does not contain", "system.xml")
	run("libraries-left-out", model.Fail, "settings of every library", "missing")
	run("pictures-left-out", model.Fail, "Every poster", "missing")
	run("one-picture-lost", model.Fail, "Every poster", "missing", "poster.jpg")
	run("one-picture-cut-off", model.Fail, "No picture is cut off", "poster.jpg")
	run("one-picture-scrambled", model.Fail, "cut off or scrambled", "poster.jpg")
	run("one-film-lost", model.Fail, "Every film", "1 of 2 files", "missing")
	run("one-film-cut-off", model.Fail, "Every film", "1 of 2 files", "wrong size")
	run("database-overwritten", model.Fail, "database is damaged")
	run("database-cut-off", model.Fail, "database is damaged")
	run("database-emptied", model.Fail, "empty file")
}
