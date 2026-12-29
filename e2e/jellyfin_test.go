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

func TestJellyfin(t *testing.T) { testJellyfin(t, release{}) }

func TestJellyfinOlder(t *testing.T) {
	testJellyfin(t, release{map[string]string{"version": "10.11.5"}, []string{"healthy", "one-picture-lost"}})
}

func testJellyfin(t *testing.T, live release) {
	l := newLab(t)
	l.release = live
	// Names with an apostrophe are common, and special in a query.
	const media = "/media/Bob's films"
	l.asRoot(`mkdir -p jellyfin "Bob's films"`)
	auth := `MediaBrowser Client="e2e", Device="e2e", DeviceId="e2e", Version="1"`
	var app, url string
	serve := func(name string) {
		l.Helper()
		app = l.start(name, "--publish=127.0.0.1::8096", "--volume="+l.live+"/jellyfin:/config", "--volume="+l.live+"/Bob's films:"+media,
			"docker.io/jellyfin/jellyfin:"+l.version("jellyfin", "version"))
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
	serve("jellyfin")
	for i, name := range []string{"Bread (2001)", "Soup é (2002)"} {
		l.sh("", "podman", "exec", app, "/usr/lib/jellyfin-ffmpeg/ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i",
			fmt.Sprintf("testsrc=duration=%d:size=320x240:rate=5", 20+i), media+"/"+name+".mp4")
	}
	// A disc copied as a folder.
	l.sh("", "podman", "exec", app, "sh", "-ec", `mkdir -p "$1/Disc (1999)/VIDEO_TS"; cd "$1/Disc (1999)/VIDEO_TS"
		/usr/lib/jellyfin-ffmpeg/ffmpeg -loglevel error -f lavfi -i testsrc=duration=30:size=720x576:rate=25 -target pal-dvd VTS_01_1.VOB
		head -c 12288 /dev/zero | tee VIDEO_TS.IFO > VTS_01_0.IFO`, "sh", media)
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
	l.backup("no-films", "--exclude="+l.live+"/Bob's films")
	serve("jellyfin-again")
	call("POST", "/Users/New", map[string]string{"Name": "someone", "Password": fakePassword}, nil)
	// Later the log may have been put into the database by itself, as it grows.
	l.backup("log-left-out", "--exclude=jellyfin.db-wal", "--exclude=jellyfin.db-shm")
	// Posters come from the films themselves; nothing is looked up on the internet.
	call("POST", "/Library/VirtualFolders?name=Films&collectionType=movies&refreshLibrary=true",
		map[string]any{"LibraryOptions": map[string]any{"SaveSubtitlesWithMedia": false,
			"PathInfos":   []any{map[string]string{"Path": media}},
			"TypeOptions": []any{map[string]any{"Type": "Movie", "MetadataFetchers": []string{}, "ImageFetchers": []string{"Screen Grabber"}}}}}, nil)
	var films []item
	l.wait("the library is read", func() error {
		var all, seen struct{ Items []item }
		call("GET", "/Items?recursive=true&includeItemTypes=Movie", nil, &all)
		call("GET", "/Items?recursive=true&includeItemTypes=Movie&imageTypes=Primary", nil, &seen)
		if films = all.Items; len(films) != 3 || len(seen.Items) < 2 {
			return fmt.Errorf("%d films, %d with a poster, want 3 and at least 2", len(films), len(seen.Items))
		}
		return nil
	})
	call("POST", "/Collections?name=Favourites&ids="+films[0].ID+","+films[1].ID, nil, nil)
	call("POST", "/Collections?name=Empty&isLocked=true", nil, nil)
	call("POST", "/Playlists", map[string]any{"Name": "Evening", "Ids": []string{films[0].ID, films[1].ID}, "UserId": login.User.ID, "MediaType": "Video"}, nil)
	call("POST", "/UserPlayedItems/"+films[0].ID+"?userId="+login.User.ID, nil, nil)
	call("POST", "/Videos/"+films[0].ID+"/Subtitles", map[string]any{"Language": "eng", "Format": "srt", "IsForced": false, "IsHearingImpaired": false,
		"Data": "MQowMDowMDowMSwwMDAgLS0+IDAwOjAwOjAyLDAwMApCcmVhZAo="}, nil)
	l.wait("the subtitle is known", func() error {
		out, err := request("GET", url+"/Items/"+films[0].ID+"?userId="+login.User.ID, map[string]string{"Authorization": auth}, nil)
		if err == nil && !strings.Contains(out, `"Type":"Subtitle"`) {
			err = fmt.Errorf("not yet")
		}
		return err
	})
	time.Sleep(5 * time.Second) // it saves pictures a moment after it lists them
	l.backup("live")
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
END
		sed -i 's|</ServerConfiguration>|<CachePath>/mnt/live/cache</CachePath>&|' jellyfin/config/system.xml
		sed -i -e "/<HardwareAccelerationType>/d" -e "/<VaapiDevice/d" -e "/<TranscodingTempPath/d" jellyfin/config/encoding.xml
sed -i 's|</EncodingOptions>|<TranscodingTempPath>/mnt/live/transcodes</TranscodingTempPath><HardwareAccelerationType>vaapi</HardwareAccelerationType><VaapiDevice>/dev/dri/renderD128</VaapiDevice>&|' jellyfin/config/encoding.xml
		grep -q /mnt/live jellyfin/config/system.xml && grep -q /mnt/live jellyfin/config/encoding.xml`)

	l.backup("healthy")
	l.backup("films-left-out", "--exclude="+l.live+"/Bob's films")
	l.backup("stale", "--time="+time.Now().AddDate(0, 0, 60).Format(time.DateTime))
	l.backup("database-left-out", "--exclude=jellyfin.db")
	l.backup("settings-left-out", "--exclude=system.xml")
	l.backup("libraries-left-out", "--exclude="+l.live+"/jellyfin/root")
	l.backup("pictures-left-out", "--exclude="+l.live+"/jellyfin/metadata")
	broken := func(tag, damage string) {
		l.asRoot("cp -a jellyfin good; cp -a \"Bob's films\" good-films; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good", "--exclude="+l.live+"/good-films")
		l.asRoot("rm -r jellyfin \"Bob's films\"; mv good jellyfin; mv good-films \"Bob's films\"")
	}
	const poster = `f=$(find jellyfin/metadata/library -name 'poster.jpg' | head -n 1); [ -f "$f" ]; `
	broken("library-settings-cut-off", "truncate -s 200 jellyfin/root/default/Films/options.xml")
	broken("collections-lost", "rm -r jellyfin/data/collections jellyfin/data/playlists")
	broken("pictures-are-error-pages", `find jellyfin/metadata -name '*.jpg' -exec sh -c 'echo "<!DOCTYPE html><html><body>502 Bad Gateway</body></html>" > "$1"' sh {} ';'`)
	broken("one-picture-lost", poster+`rm "$f"`)
	broken("one-picture-cut-off", poster+`truncate -s $(($(wc -c < "$f") - 100)) "$f"`)
	broken("one-picture-scrambled", poster+`s=$(wc -c < "$f"); head -c $s /dev/urandom > "$f"`)
	broken("subtitles-lost", `f=$(find jellyfin Bob* -name '*.srt'); echo "$f" | grep -q ^jellyfin/; rm "$f"`)
	broken("one-film-lost", "rm Bob*/Bread*")
	broken("one-film-cut-off", "truncate -s 5000 Bob*/Bread*")
	broken("database-overwritten", "dd if=/dev/zero of=jellyfin/data/jellyfin.db bs=4096 seek=12 count=20 conv=notrunc 2>/dev/null")
	broken("database-cut-off", "truncate -s $(($(wc -c < jellyfin/data/jellyfin.db) / 2)) jellyfin/data/jellyfin.db")
	broken("database-emptied", ": > jellyfin/data/jellyfin.db")

	run := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "jellyfin", want: want, says: says, vars: map[string]string{
			"config": "jellyfin", "media": "Bob's films", "media_path": media, "min_users": "2", "min_items": "2"}})
	}
	minimal := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "jellyfin", want: want, says: says, vars: map[string]string{"config": "jellyfin"}})
	}
	run("healthy", model.Pass, "Every film", "All 3 files")
	run("live", model.Pass, "Every film", "All 3 files")
	folder := func(name, tag, path, elsewhere string, want model.Status, says ...string) {
		l.drill(drill{name: name, tag: tag, recipe: "jellyfin", want: want, says: says, vars: map[string]string{
			"config": "jellyfin", "media": "Bob's films", "media_path": path, "media_elsewhere": elsewhere}})
	}
	folder("one-film-lost-slash", "one-film-lost", media+"/", "", model.Fail, "Every film", "1 of 3 files", "missing")
	folder("wrong-media-path", "healthy", "/films", "", model.Error, "not looked at", media)
	folder("other-films-on-purpose", "healthy", "/films", "/tv, "+media, model.Pass, "Every film")
	minimal("films-left-out", model.Pass, "Jellyfin shows its accounts")
	run("stale", model.Fail, "in use shortly before", "60 days")
	minimal("no-films", model.Fail, "libraries have films", "returned 0")
	run("log-left-out", model.Fail, "has user accounts", "returned 1")
	run("database-left-out", model.Fail, "does not contain", "jellyfin.db")
	run("settings-left-out", model.Fail, "does not contain", "system.xml")
	run("libraries-left-out", model.Fail, "settings of every library", "missing")
	run("pictures-left-out", model.Fail, "Every poster", "missing")
	run("library-settings-cut-off", model.Fail, "are whole", "root/default/Films/options.xml")
	run("collections-lost", model.Fail, "Every collection and playlist", "3 of 3 files", "missing")
	run("pictures-are-error-pages", model.Fail, "cut off or scrambled", "poster.jpg")
	run("one-picture-lost", model.Fail, "Every poster", "missing", "poster.jpg")
	run("one-picture-cut-off", model.Fail, "No picture is cut off", "poster.jpg")
	run("one-picture-scrambled", model.Fail, "cut off or scrambled", "poster.jpg")
	run("subtitles-lost", model.Fail, "Every poster", "missing", ".srt")
	run("one-film-lost", model.Fail, "Every film", "1 of 3 files", "missing")
	run("one-film-cut-off", model.Fail, "Every film", "1 of 3 files", "wrong size")
	run("database-overwritten", model.Fail, "database is damaged")
	run("database-cut-off", model.Fail, "database is damaged")
	run("database-emptied", model.Fail, "empty file")
}
