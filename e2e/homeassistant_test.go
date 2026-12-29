//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestHomeAssistant(t *testing.T) { testHomeAssistant(t, release{}) }

func TestHomeAssistantOlder(t *testing.T) {
	testHomeAssistant(t, release{map[string]string{"version": "2025.1.4"}, []string{"healthy", "one-automation-lost"}})
}

func testHomeAssistant(t *testing.T, live release) {
	l := newLab(t)
	l.release = live
	l.asRoot("mkdir -p ../nas/films")
	l.asRoot(`mkdir -p homeassistant/custom_components/teapot homeassistant/custom_components/kettle homeassistant/themes; cd homeassistant
		cat > configuration.yaml <<'END'
default_config:
homeassistant:
  packages:
    http: !include packages/web.yaml
  allowlist_external_dirs: [/mnt/nas, /config/themes]
  media_dirs: {films: /mnt/nas/films}
  latitude: !env_var LIVE_LATITUDE 52.1
automation: !include automations.yaml
script: !include scripts.yaml
template: !include_dir_merge_list sensors
http:
  # A comment
  ip_ban_enabled: true

  login_attempts_threshold: 5
sensor:
  - platform: kettle
  - platform: urn
  - platform: samovar # was removed long ago
input_boolean:
  guests:
    name: !secret guests
END
		echo 'guests: Guests are here' > secrets.yaml
		mkdir packages sensors
		printf -- '- sensor:\n    - name: Power total\n      unique_id: power-total\n      state: "{{ 40 + 2 }}"\n' > sensors/power.yaml
		cat > packages/web.yaml <<'END'
automation:
  - id: "1003"
    alias: Certificate
    triggers: [{trigger: time, at: "08:00:00"}]
    actions: [{action: input_boolean.turn_on, target: {entity_id: input_boolean.guests}}]
END
		cat > scripts.yaml <<'END'
good_night:
  alias: Good night
  sequence:
    - action: input_boolean.turn_off
      target: {entity_id: input_boolean.guests}
END
		cat > automations.yaml <<'END'
- id: "1001"
  alias: Morning
  triggers: [{trigger: time, at: "07:00:00"}]
  actions: [{action: input_boolean.turn_on, target: {entity_id: input_boolean.guests}}]
- id: "1002"
  alias: Evening
  triggers: [{trigger: time, at: "22:00:00"}]
  actions: [{action: input_boolean.turn_off, target: {entity_id: input_boolean.guests}}]
- id: "1005"
  alias: Tea
  triggers: [{trigger: kettle}]
  actions: [{action: input_boolean.turn_on, target: {entity_id: input_boolean.guests}}]
- id: "1004"
  alias: Noon
  use_blueprint: {path: someone/noon.yaml, input: {switch: input_boolean.guests}}
END
		mkdir -p blueprints/automation/someone
		cat > blueprints/automation/someone/noon.yaml <<'END'
blueprint:
  name: At noon
  domain: automation
  input: {switch: {name: Switch}}
triggers: [{trigger: time, at: "12:00:00"}]
actions: [{action: input_boolean.turn_on, target: {entity_id: !input switch}}]
END
		: > custom_components/kettle/__init__.py
		echo '{"domain": "kettle", "name": "Kettle", "version": "1.0.0", "documentation": "https://example.com", "codeowners": [], "requirements": ["cowsay==6.1", "pyfiglet==1.0.2"], "iot_class": "calculated"}' > custom_components/kettle/manifest.json
		# An automation that waits for an integration whose packages the drill cannot fetch.
		cat > custom_components/kettle/trigger.py <<'END'
import voluptuous as vol
TRIGGER_SCHEMA = vol.Schema({vol.Required("platform"): "kettle"}, extra=vol.ALLOW_EXTRA)
async def async_attach_trigger(hass, config, action, trigger_info):
    return lambda: None
END
		cat > custom_components/kettle/sensor.py <<'END'
import cowsay
from homeassistant.components.sensor import SensorEntity

class Kettle(SensorEntity):
    _attr_name = "Kettle"
    _attr_unique_id = "kettle-1"
    _attr_native_value = 95

def setup_platform(hass, config, add_entities, discovery_info=None):
    add_entities([Kettle()])
END
		# As older ones do it, without a unique ID, so that Home Assistant does not list it.
		mkdir custom_components/urn
		: > custom_components/urn/__init__.py
		echo '{"domain": "urn", "name": "Urn", "version": "1.0.0", "documentation": "https://example.com", "codeowners": [], "requirements": [], "iot_class": "calculated"}' > custom_components/urn/manifest.json
		cat > custom_components/urn/sensor.py <<'END'
from homeassistant.components.sensor import SensorEntity

class Urn(SensorEntity):
    _attr_name = "Urn"
    _attr_native_value = 95

def setup_platform(hass, config, add_entities, discovery_info=None):
    add_entities([Urn()])
END
		cat > custom_components/teapot/manifest.json <<'END'
{"domain": "teapot", "name": "Teapot", "version": "1.0.0", "documentation": "https://example.com", "codeowners": [], "requirements": [], "config_flow": true, "iot_class": "calculated"}
END
		cat > custom_components/teapot/__init__.py <<'END'
async def async_setup_entry(hass, entry):
    hass.states.async_set("teapot.kitchen", "hot")
    return True

async def async_unload_entry(hass, entry):
    return True
END
		cat > custom_components/teapot/config_flow.py <<'END'
from homeassistant.config_entries import ConfigFlow

class TeapotFlow(ConfigFlow, domain="teapot"):
    VERSION = 1
END`)
	var app, address, token string
	call := func(method, path, contentType, body string) (string, error) {
		return request(method, address+path, map[string]string{"Authorization": "Bearer " + token, "Content-Type": contentType}, strings.NewReader(body))
	}
	serve := func(name string) {
		l.Helper()
		app = l.start(name, "--publish=127.0.0.1::8123", "--volume="+l.live+"/homeassistant:/config", "--volume="+l.dir+"/nas:/mnt/nas",
			"docker.io/homeassistant/home-assistant:"+l.version("homeassistant", "version"))
		address = l.address(app, "8123")
	}
	serve("homeassistant")
	l.wait("home assistant starts", func() error { _, err := call("GET", "/api/onboarding", "", ""); return err })

	client := address + "/"
	var made struct {
		Code string `json:"auth_code"`
	}
	body, err := json.Marshal(map[string]string{"client_id": client, "name": "Boss", "username": "boss", "password": fakePassword, "language": "en"})
	l.must(err)
	l.must(json.Unmarshal([]byte(l.request("POST", address+"/api/onboarding/users", map[string]string{"Content-Type": "application/json"}, bytes.NewReader(body))), &made))
	var login struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {made.Code}, "client_id": {client}}
	l.must(json.Unmarshal([]byte(l.request("POST", address+"/auth/token", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, strings.NewReader(form.Encode()))), &login))
	token = login.Access
	for _, step := range []string{"core_config", "analytics"} {
		_, err := call("POST", "/api/onboarding/"+step, "application/json", "{}")
		l.must(err)
	}
	_, err = call("POST", "/api/onboarding/integration", "application/json", fmt.Sprintf(`{"client_id": %q, "redirect_uri": %q}`, client, client))
	l.must(err)
	running := func() error {
		out, err := call("GET", "/api/config", "", "")
		if err == nil && !strings.Contains(out, `"RUNNING"`) {
			err = fmt.Errorf("still starting")
		}
		return err
	}
	l.wait("home assistant runs", running)
	time.Sleep(10 * time.Second) // the history is written every few seconds
	// Until the first restart, or some megabytes, everything is in the log.
	l.backup("log-left-out", "--exclude=home-assistant_v2.db-wal", "--exclude=home-assistant_v2.db-shm")
	l.stop(app)
	// An integration added by hand, as after its set-up in the browser.
	l.asRoot(`cd homeassistant/.storage
		sed -i 's/^    "entries": \[/&\n      {"created_at":"2026-01-01T00:00:00+00:00","data":{},"disabled_by":null,"discovery_keys":{},"domain":"teapot","entry_id":"01J00000000000000000TEAP0T","minor_version":1,"modified_at":"2026-01-01T00:00:00+00:00","options":{},"pref_disable_new_entities":false,"pref_disable_polling":false,"source":"user","subentries":[],"title":"Teapot","unique_id":null,"version":1},/' core.config_entries
		grep -q teapot core.config_entries
		# One that a new version of Home Assistant no longer has. Its entry stays, and works no more.
		python3 -I - <<'END'
import copy, json
def change(name, key, more):
    with open(name) as f: d = json.load(f)
    rows = d["data"][key]
    rows.append(dict(copy.deepcopy(rows[0]), **more))
    with open(name, "w") as f: json.dump(d, f, indent=2)
change("core.config_entries", "entries", {"domain": "kiln", "entry_id": "01J000000000000000000K1LN0", "title": "Kiln"})
change("core.entity_registry", "entities", {"entity_id": "sensor.kiln", "id": "0123456789abcdef0123456789abcd00", "unique_id": "kiln-1", "platform": "kiln",
    "config_entry_id": "01J000000000000000000K1LN0", "device_id": None, "capabilities": None, "original_name": "Kiln"})
END`)
	serve("homeassistant-again")
	l.wait("home assistant runs again", func() error {
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {login.Refresh}, "client_id": {client}}
		out, err := request("POST", address+"/auth/token", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		l.must(json.Unmarshal([]byte(out), &login))
		token = login.Access
		return running()
	})
	l.wait("the teapot is hot", func() error { _, err := call("GET", "/api/states/teapot.kitchen", "", ""); return err })
	if out, err := call("GET", "/api/states/sensor.kiln", "", ""); err != nil || !strings.Contains(out, "unavailable") {
		l.Fatal("the kiln: ", out, err)
	}
	time.Sleep(10 * time.Second)
	l.backup("live")
	l.stop(app)
	// What the dashboards use.
	l.asRoot(`cd homeassistant; mkdir -p www/community/clock image/0123456789abcdef0123456789abcdef
		echo x | tee "www/ground floor.png" www/community/clock/clock.js > image/0123456789abcdef0123456789abcdef/original
		cat > .storage/lovelace.house <<'END'
{"version": 1, "minor_version": 1, "key": "lovelace.house", "data": {"config": {"views": [{"cards": [
  {"type": "picture", "image": "/local/ground%20floor.png?v=2"}, {"type": "picture", "image": "/local/deleted-long-ago.png"},
  {"type": "picture", "image": "/api/image/serve/0123456789abcdef0123456789abcdef/512x512"}]}]}}}
END
		echo '{"version": 1, "minor_version": 1, "key": "lovelace_resources", "data": {"items": [{"id": "1", "type": "module", "url": "/hacsfiles/clock/clock.js?hacstag=1"}]}}' > .storage/lovelace_resources
		sed -i '0,/"area_id": *null/s//"area_id": "kitchen"/' .storage/core.entity_registry; grep -q '"area_id": *"kitchen"' .storage/core.entity_registry
		printf 'lovelace:\n  dashboards:\n    kitchen-wall: {mode: yaml, title: Kitchen, filename: dashboards/kitchen.yaml}\n' >> configuration.yaml
		mkdir dashboards; echo 'views: []' > dashboards/kitchen.yaml`)
	age := "newest"
	if l.vars != nil {
		age = "older"
	}
	l.asRoot(`cd homeassistant
		# Older versions have these settings only in configuration.yaml.
		if grep -q '"stable"' .storage/http; then
			sed -i 's/"server_port": 8123/"server_port": 8443, "server_host": ["192.0.2.10"], "ssl_certificate": "\/ssl\/live.pem", "ssl_key": "\/ssl\/live.key"/' .storage/http
			grep -q live.pem .storage/http
		else [ "$1" = older ]; fi
		sed -i '/^http:/,/threshold/d' configuration.yaml
		printf 'http: {\n  ssl_certificate: /ssl/live.pem,\n  ssl_key: /ssl/live.key\n}\n' >> packages/web.yaml
		printf '"http" : &web\n  ssl_certificate: /ssl/live.pem\n  ssl_key: /ssl/live.key' >> configuration.yaml
		# A device that was found and never wanted, by an integration that is gone; an old
		# account whose name was typed with a capital; what a power cut leaves behind.
		sed -i 's/^    "entries": \[/&\n      {"created_at":"2024-01-01T00:00:00+00:00","data":{},"disabled_by":null,"discovery_keys":{},"domain":"gateway","entry_id":"01J0000000000000000IGN0RED","minor_version":1,"modified_at":"2024-01-01T00:00:00+00:00","options":{},"pref_disable_new_entities":false,"pref_disable_polling":false,"source":"ignore","subentries":[],"title":"Gateway","unique_id":"abc","version":1},/' .storage/core.config_entries
		grep -q '"gateway"' .storage/core.config_entries
		sed -i 's/"username": "boss"/"username": "Boss"/' .storage/auth_provider.homeassistant
		grep -q '"Boss"' .storage/auth_provider.homeassistant
		: > .storage/tmpabcd1234`, age)

	l.backup("healthy")
	l.backup("stale", "--time="+time.Now().AddDate(0, 0, 60).Format(time.DateTime))
	l.backup("hidden-folder-left-out", "--exclude=.storage")
	l.backup("history-left-out", "--exclude=home-assistant_v2.db*")
	l.backup("secrets-left-out", "--exclude=secrets.yaml")
	l.backup("added-integrations-left-out", "--exclude=custom_components")
	l.backup("passwords-left-out", "--exclude=auth_provider.homeassistant")
	broken := func(tag, damage string) {
		l.asRoot("cp -a homeassistant good; cd homeassistant; " + damage)
		l.backup(tag, "--exclude="+l.live+"/good")
		l.asRoot("rm -r homeassistant; mv good homeassistant")
	}
	half := func(file string) string { return fmt.Sprintf(`truncate -s $(($(wc -c < %[1]s) / 2)) %[1]s`, file) }
	broken("areas-emptied", ": > .storage/core.area_registry")
	broken("areas-lost", "rm .storage/core.area_registry")
	broken("folder-of-settings-lost", "rm -r themes")
	broken("yaml-integration-lost", "rm -r custom_components/kettle")
	broken("integration-without-id-lost", "rm -r custom_components/urn")
	broken("integration-without-its-program", "rm custom_components/kettle/*.py")
	broken("entities-lost", "rm .storage/core.entity_registry")
	broken("entities-cut-off", half(".storage/core.entity_registry"))
	broken("accounts-cut-off", half(".storage/auth"))
	broken("accounts-emptied", `sed -i 's/"system_generated": false/"system_generated": true/' .storage/auth`)
	broken("one-automation-lost", `sed -i '/1002/,$d' automations.yaml`)
	broken("automations-emptied", ": > automations.yaml")
	broken("blueprint-lost", "rm -r blueprints/automation/someone")
	broken("variable-unknown", "sed -i 's/ 52.1$//' configuration.yaml; grep -q 'LATITUDE$' configuration.yaml")
	broken("sensors-lost", "rm -r sensors")
	broken("helper-lost", `sed -i '/^input_boolean:/,/secret guests/d' configuration.yaml`)
	broken("pictures-lost", "rm -r image")
	broken("cards-lost", "rm -r www")
	broken("yaml-dashboard-lost", "rm -r dashboards")
	broken("scripts-emptied", ": > scripts.yaml")
	broken("automations-lost", "rm automations.yaml")
	broken("settings-emptied", ": > configuration.yaml")
	broken("settings-cut-off", "truncate -s 60 configuration.yaml")
	broken("history-overwritten", "dd if=/dev/zero of=home-assistant_v2.db bs=4096 seek=12 count=20 conv=notrunc 2>/dev/null")
	broken("history-cut-off", half("home-assistant_v2.db"))
	broken("history-emptied", ": > home-assistant_v2.db")

	run := func(name string, want model.Status, says ...string) {
		l.Helper()
		l.drill(drill{name: name, recipe: "homeassistant", want: want, says: says, vars: map[string]string{"config": "homeassistant", "min_entities": "5"}})
	}
	run("healthy", model.Pass, "No automation, script, scene, helper or template sensor got lost")
	run("live", model.Pass, "No automation, script, scene, helper or template sensor got lost")
	run("stale", model.Fail, "running shortly before", "60 days")
	run("log-left-out", model.Fail, "The history is undamaged")
	run("hidden-folder-left-out", model.Fail, "are there and whole", "auth is missing")
	run("history-left-out", model.Fail, "does not contain", "home-assistant_v2.db")
	run("secrets-left-out", model.Fail, "recovery mode")
	run("added-integrations-left-out", model.Fail, "added by hand", "custom_components/teapot")
	run("yaml-integration-lost", model.Fail, "added by hand", "custom_components/kettle")
	run("integration-without-id-lost", model.Fail, "added by hand", "custom_components/urn")
	run("integration-without-its-program", model.Fail, "added by hand", "custom_components/kettle")
	run("areas-emptied", model.Fail, "are there and whole", "core.area_registry is damaged")
	run("areas-lost", model.Fail, "are there and whole", "core.area_registry is missing")
	run("folder-of-settings-lost", model.Fail, "recovery mode", "/config/themes is missing")
	run("passwords-left-out", model.Fail, "with their passwords", "1 accounts lack")
	run("entities-lost", model.Fail, "are there and whole", "core.entity_registry is missing")
	run("entities-cut-off", model.Fail, "are there and whole", "core.entity_registry is damaged")
	run("accounts-cut-off", model.Fail, "are there and whole", "auth is damaged")
	run("accounts-emptied", model.Fail, "accounts are there", "0 accounts")
	run("one-automation-lost", model.Fail, "got lost", "automation.evening")
	run("automations-emptied", model.Fail, "got lost", "automation.morning", "automation.evening")
	run("blueprint-lost", model.Fail, "got lost", "blueprints/automation/someone/noon.yaml")
	run("variable-unknown", model.Error, "recovery mode", "the environment variable LIVE_LATITUDE")
	run("sensors-lost", model.Fail, "got lost", "sensor.power_total")
	run("helper-lost", model.Fail, "got lost", "input_boolean.guests")
	run("pictures-lost", model.Fail, "The files that dashboards", "image/0123456789abcdef0123456789abcdef")
	run("cards-lost", model.Fail, "The files that dashboards", "www/community/clock/clock.js", "www/ground floor.png")
	run("yaml-dashboard-lost", model.Fail, "The files that dashboards", "dashboards/kitchen.yaml")
	run("scripts-emptied", model.Fail, "got lost", "script.good_night")
	run("automations-lost", model.Fail, "recovery mode", "automations.yaml is missing")
	run("settings-emptied", model.Fail, "configuration.yaml")
	run("settings-cut-off", model.Fail, "got lost")
	run("history-overwritten", model.Fail, "database is damaged")
	run("history-cut-off", model.Fail, "database is damaged")
	run("history-emptied", model.Fail, "empty file")
}
