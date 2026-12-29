//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

// Clients encrypt before they send, and the server stores what it gets. This has the
// right shape and says nothing.
const sealed = "2.AAAAAAAAAAAAAAAAAAAAAA==|AAAAAAAAAAAAAAAAAAAAAA==|AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

type vault struct {
	*lab
	url  string
	auth map[string]string
}

func (v *vault) post(path string, body any) string {
	v.Helper()
	data, err := json.Marshal(body)
	v.must(err)
	headers := map[string]string{"Content-Type": "application/json"}
	for k, val := range v.auth {
		headers[k] = val
	}
	return v.request("POST", v.url+path, headers, bytes.NewReader(data))
}

func (v *vault) signUp(email string) {
	v.Helper()
	const hash = "bm90LWEtcmVhbC1oYXNo"
	if v.version("vaultwarden", "version") < "1.38" { // compared as text, which is right for these versions
		v.post("/identity/accounts/register", map[string]any{"email": email, "name": "Example", "masterPasswordHash": hash,
			"key": sealed, "kdf": 0, "kdfIterations": 600000, "keys": map[string]any{"publicKey": "AAAA", "encryptedPrivateKey": sealed}})
	} else {
		token := strings.Trim(v.post("/identity/accounts/register/send-verification-email",
			map[string]any{"email": email, "name": "Example"}), "\"\n")
		unlock := map[string]any{"kdfType": 0, "iterations": 600000}
		v.post("/identity/accounts/register/finish", map[string]any{
			"email": email, "emailVerificationToken": token,
			"masterPasswordAuthentication": map[string]any{"kdf": unlock, "salt": email, "masterPasswordAuthenticationHash": hash},
			"masterPasswordUnlock":         map[string]any{"kdf": unlock, "salt": email, "masterKeyWrappedUserKey": sealed},
			"userAsymmetricKeys":           map[string]any{"publicKey": "AAAA", "encryptedPrivateKey": sealed},
		})
	}
	form := url.Values{"grant_type": {"password"}, "username": {email}, "password": {hash}, "scope": {"api offline_access"},
		"client_id": {"web"}, "deviceType": {"9"}, "deviceName": {"e2e"}, "deviceIdentifier": {"00000000-0000-4000-8000-000000000001"}}
	var login struct {
		Token string `json:"access_token"`
	}
	v.must(json.Unmarshal([]byte(v.request("POST", v.url+"/identity/connect/token",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Bitwarden-Client-Version": "2026.5.0"}, strings.NewReader(form.Encode()))), &login))
	v.auth = map[string]string{"Authorization": "Bearer " + login.Token}
}

func (v *vault) addLogin() (id string) {
	v.Helper()
	var item struct {
		ID string `json:"id"`
	}
	v.must(json.Unmarshal([]byte(v.post("/api/ciphers", map[string]any{"type": 1, "name": sealed,
		"login": map[string]any{"username": sealed, "password": sealed}})), &item))
	return item.ID
}

func (v *vault) attach(item string, size int) {
	v.Helper()
	var slot struct {
		ID string `json:"attachmentId"`
	}
	v.must(json.Unmarshal([]byte(v.post("/api/ciphers/"+item+"/attachment/v2",
		map[string]any{"key": sealed, "fileName": sealed, "fileSize": size})), &slot))
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("data", sealed)
	v.must(err)
	_, err = part.Write(bytes.Repeat([]byte("x"), size))
	v.must(err)
	v.must(form.Close())
	headers := map[string]string{"Content-Type": form.FormDataContentType(), "Authorization": v.auth["Authorization"]}
	v.request("POST", v.url+"/api/ciphers/"+item+"/attachment/"+slot.ID, headers, &body)
}

// sendFile makes a Send with a file in it.
func (v *vault) sendFile(size int) {
	v.Helper()
	var made struct{ URL string }
	v.must(json.Unmarshal([]byte(v.post("/api/sends/file/v2", map[string]any{"type": 1, "authType": 2, "key": sealed, "name": sealed, "disabled": false, "hideEmail": false,
		"deletionDate": time.Now().AddDate(0, 0, 20).UTC().Format(time.RFC3339), "file": map[string]any{"fileName": sealed}, "fileLength": size})), &made))
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("data", sealed)
	v.must(err)
	_, err = part.Write(bytes.Repeat([]byte("x"), size))
	v.must(err)
	v.must(form.Close())
	v.request("POST", v.url+"/api"+made.URL, map[string]string{"Content-Type": form.FormDataContentType(), "Authorization": v.auth["Authorization"]}, &body)
}

func TestVaultwarden(t *testing.T) { testVaultwarden(t, release{}) }

func TestVaultwardenOlder(t *testing.T) {
	testVaultwarden(t, release{map[string]string{"version": "1.30.0"}, []string{"healthy", "one-attachment-cut-off"}})
}

func testVaultwarden(t *testing.T, live release) {
	l := newLab(t)
	l.release = live
	image := "docker.io/vaultwarden/server:" + l.version("vaultwarden", "version")
	l.asRoot("mkdir -p vaultwarden/data")
	app := l.start("vaultwarden", "--publish=127.0.0.1::80", "--volume="+l.live+"/vaultwarden/data:/data", image)
	v := &vault{lab: l, url: l.address(app, "80")}
	l.wait("vaultwarden starts", func() error { _, err := request("GET", v.url+"/alive", nil, nil); return err })
	l.backup("no-users")

	v.signUp("someone@example.com")
	l.backup("no-items")
	item := v.addLogin()
	l.backup("no-attachments-yet")
	for _, size := range []int{5000, 70000, 1} {
		v.attach(item, size)
	}
	v.sendFile(3000)
	// Copied while the app runs, with and without the log that holds the newest changes.
	l.backup("live")
	l.backup("log-left-out", "--exclude=db.sqlite3-wal", "--exclude=db.sqlite3-shm")
	l.stop(app)
	// What the admin panel saves wins over the settings of the container.
	l.asRoot(`printf '{\n  "domain": "https://example.com/vault",\n  "signups_allowed": false,\n  "use_sendmail": true,\n  "sendmail_command": "/opt/mail/send",\n  "smtp_from": "vault@example.com"\n}' > vaultwarden/data/config.json`)

	l.backup("healthy")
	l.backup("stale", "--time="+time.Now().AddDate(0, 0, 60).Format(time.DateTime))
	l.backup("attachments-left-out", "--exclude=attachments")
	l.backup("database-left-out", "--exclude=db.sqlite3")
	broken := func(tag, damage string) {
		l.asRoot("cp -a vaultwarden good; cd vaultwarden/data; " + damage)
		l.backup(tag)
		l.asRoot("rm -r vaultwarden; mv good vaultwarden")
	}
	first := `f=$(find attachments -type f -size +10k); `
	broken("sends-lost", "rm -r sends")
	broken("one-attachment-lost", first+`rm "$f"`)
	broken("one-attachment-cut-off", first+`truncate -s 60000 "$f"`)
	broken("one-attachment-emptied", first+`: > "$f"`)
	broken("database-overwritten", `dd if=/dev/zero of=db.sqlite3 bs=4096 seek=12 count=8 conv=notrunc 2>/dev/null`)
	broken("database-header-lost", `dd if=/dev/zero of=db.sqlite3 bs=100 count=1 conv=notrunc 2>/dev/null`)
	broken("database-cut-off", `truncate -s 150000 db.sqlite3`)
	broken("database-emptied", `: > db.sqlite3`)
	broken("copy-job-stopped", "touch -d '20 days ago' db.sqlite3")
	broken("wrong-file", `echo "backup job failed" > db.sqlite3`)

	run := func(name string, want model.Status, says ...string) {
		l.drill(drill{name: name, recipe: "vaultwarden", want: want, says: says,
			vars: map[string]string{"data": "vaultwarden/data"}})
	}
	run("healthy", model.Pass, "All 4 files")
	l.drill(drill{name: "healthy-under-a-path", tag: "healthy", recipe: "vaultwarden", want: model.Pass,
		vars: map[string]string{"data": "vaultwarden/data", "web_path": "/vault"}})
	l.drill(drill{name: "healthy-copy", tag: "healthy", recipe: "vaultwarden", want: model.Pass, vars: map[string]string{"data": "vaultwarden/data", "copy_age": "2d"}})
	l.drill(drill{name: "copy-job-stopped", recipe: "vaultwarden", want: model.Fail, vars: map[string]string{"data": "vaultwarden/data", "copy_age": "2d"}, says: []string{"20 days"}})
	run("live", model.Pass, "All 4 files")
	run("no-attachments-yet", model.Pass, "no files")
	run("no-users", model.Fail, "user accounts", "returned 0")
	run("no-items", model.Fail, "saved items", "returned 0")
	run("log-left-out", model.Fail, "returned 0")
	run("attachments-left-out", model.Fail, "Every attachment", "3 of 4 files", "missing")
	run("database-left-out", model.Fail, "does not contain", "db.sqlite3")
	run("sends-lost", model.Fail, "1 of 4 files", "missing", "sends/")
	run("one-attachment-lost", model.Fail, "1 of 4 files", "missing")
	run("one-attachment-cut-off", model.Fail, "1 of 4 files", "cut off")
	run("one-attachment-emptied", model.Fail, "1 of 4 files", "cut off")
	run("database-overwritten", model.Fail, "database is damaged")
	run("database-header-lost", model.Fail, "damaged")
	run("database-cut-off", model.Fail, "damaged")
	run("database-emptied", model.Fail, "empty file")
	run("wrong-file", model.Fail, "not a readable SQLite database")
	l.drill(drill{name: "unreachable-repository", recipe: "vaultwarden", want: model.Error, repo: l.dir + "/not-mounted",
		says: []string{"no restic repository"}, vars: map[string]string{"data": "vaultwarden/data"}})
	run("stale", model.Fail, "newest entry", "60 days")
}
