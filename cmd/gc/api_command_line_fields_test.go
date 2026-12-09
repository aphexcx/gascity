package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// Command lines come from the config file, not from a request: these tests
// drive the supervisor API over a real controllerState and a real city.toml,
// so a refusal is checked against the bytes on disk, not against a fake.

// commandLineFieldsCity names one city-level provider and one agent so every
// write route below has a target that exists in the file.
const commandLineFieldsCity = "[workspace]\nname = \"" + charCityName + "\"\nprefix = \"gc\"\n" +
	"\n[providers.custom]\nbase = \"builtin:claude\"\n" +
	"\n[[agent]]\nname = \"worker\"\nprovider = \"custom\"\n"

// apiProblem is the subset of the API's RFC 9457 problem body these tests read.
type apiProblem struct {
	Status int `json:"status"`
	Errors []struct {
		Location string `json:"location"`
		Message  string `json:"message"`
	} `json:"errors"`
}

func (p apiProblem) namesLocation(location string) bool {
	for _, e := range p.Errors {
		if e.Location == location {
			return true
		}
	}
	return false
}

// namesBodyField reports whether the problem names a body field: at its own
// location, or, for a missing required property, at "body" with the property
// named in the message (the API's format for every required field).
func (p apiProblem) namesBodyField(field string) bool {
	if p.namesLocation("body." + field) {
		return true
	}
	for _, e := range p.Errors {
		if e.Location == "body" && strings.Contains(e.Message, "required property "+field+" ") {
			return true
		}
	}
	return false
}

func newCommandLineFieldsHandler(t *testing.T, cs *controllerState) http.Handler {
	t.Helper()
	return api.NewSupervisorMux(&singleCityStateResolver{state: cs}, nil, false, "controller", "test", time.Now()).
		WithAnyHostAllowed().
		Handler()
}

func serveAPIWrite(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GC-Request", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// mergeBodyField returns base with one more top-level JSON property.
func mergeBodyField(t *testing.T, base, field string, value any) string {
	t.Helper()
	body := map[string]any{}
	if err := json.Unmarshal([]byte(base), &body); err != nil {
		t.Fatalf("decode base body %q: %v", base, err)
	}
	body[field] = value
	out, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode body: %v", err)
	}
	return string(out)
}

func TestAPIProviderAndAgentPatchBodiesRefuseCommandLineFields(t *testing.T) {
	city := "/v0/city/" + charCityName
	commandValue := map[string]any{
		"command":     "true",
		"acp_command": "true",
		"args":        []string{"x"},
		"acp_args":    []string{"x"},
		"args_append": []string{"x"},
		"prompt_flag": "-p",
		"env":         map[string]string{"GC_TEST_VAR": "1"},
		"work_dir":    "/",
	}
	routes := []struct {
		method, path, base string
		fields             []string
	}{
		{
			method: http.MethodPost, path: city + "/providers",
			base:   `{"name":"fresh","base":"builtin:claude"}`,
			fields: []string{"command", "acp_command", "args", "acp_args", "args_append", "prompt_flag", "env"},
		},
		{
			method: http.MethodPatch, path: city + "/provider/custom",
			base:   `{}`,
			fields: []string{"command", "acp_command", "args", "acp_args", "args_append", "prompt_flag", "env"},
		},
		{
			method: http.MethodPut, path: city + "/patches/providers",
			base:   `{"name":"custom"}`,
			fields: []string{"command", "acp_command", "args", "acp_args", "prompt_flag", "env"},
		},
		{
			method: http.MethodPut, path: city + "/patches/agents",
			base:   `{"name":"worker"}`,
			fields: []string{"env", "work_dir"},
		},
	}
	for _, route := range routes {
		for _, field := range route.fields {
			t.Run(route.method+" "+strings.TrimPrefix(route.path, city)+" "+field, func(t *testing.T) {
				h := newCharCity(t, commandLineFieldsCity, nil)
				handler := newCommandLineFieldsHandler(t, h.cs)
				tomlPath := filepath.Join(h.cityPath, "city.toml")
				before, err := os.ReadFile(tomlPath)
				if err != nil {
					t.Fatal(err)
				}

				rec := serveAPIWrite(t, handler, route.method, route.path, mergeBodyField(t, route.base, field, commandValue[field]))

				if rec.Code != http.StatusUnprocessableEntity {
					t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
				}
				var problem apiProblem
				if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
					t.Fatalf("decode problem body: %v; body=%s", err, rec.Body.String())
				}
				if !problem.namesLocation("body." + field) {
					t.Fatalf("problem does not name body.%s: %s", field, rec.Body.String())
				}
				after, err := os.ReadFile(tomlPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) {
					t.Fatalf("city.toml changed on a refused request:\nbefore:\n%s\nafter:\n%s", before, after)
				}
			})
		}
	}
}

func TestAPICityCreateRefusesStartCommand(t *testing.T) {
	h := newCharCity(t, charCityBasic, nil)
	reloads := 0
	oldReload := reloadSupervisorNoWaitHook
	reloadSupervisorNoWaitHook = func() error {
		reloads++
		return nil
	}
	t.Cleanup(func() { reloadSupervisorNoWaitHook = oldReload })

	handler := api.NewSupervisorMux(&singleCityStateResolver{state: h.cs}, mustNewCityInitService(t), false, "controller", "test", time.Now()).
		WithAnyHostAllowed().
		Handler()
	newCityDir := filepath.Join(t.TempDir(), "new-city")
	body := mergeBodyField(t, `{"dir":"`+newCityDir+`"}`, "start_command", "true")

	rec := serveAPIWrite(t, handler, http.MethodPost, "/v0/city", body)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
	}
	var problem apiProblem
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
		t.Fatalf("decode problem body: %v; body=%s", err, rec.Body.String())
	}
	if !problem.namesLocation("body.start_command") {
		t.Fatalf("problem does not name body.start_command: %s", rec.Body.String())
	}
	if _, err := os.Stat(newCityDir); !os.IsNotExist(err) {
		t.Fatalf("city directory exists after a refused create (stat err=%v)", err)
	}
	entries, err := supervisor.NewRegistry(supervisor.RegistryPath()).List()
	if err != nil {
		t.Fatalf("list registry: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("registry entries = %+v, want none after a refused create", entries)
	}
	if reloads != 0 {
		t.Fatalf("supervisor reloads = %d, want 0 after a refused create", reloads)
	}
}

// patchFieldsCity carries a provider patch and an agent patch whose command
// lines were written in the config file, for the PUT tests below.
const patchFieldsCity = commandLineFieldsCity +
	"\n[[patches.providers]]\nname = \"custom\"\nbase = \"builtin:claude\"\ncommand = \"custom-cli\"\n" +
	"args = [\"--from-config\"]\nargs_append = [\"--appended\"]\nprompt_flag = \"-p\"\n" +
	"env = { GC_TEST_FROM_CONFIG = \"1\" }\n" +
	"\n[[patches.agent]]\nname = \"worker\"\nwork_dir = \"work\"\npre_start = [\"true\"]\n" +
	"env = { GC_TEST_FROM_CONFIG = \"1\" }\n"

func loadPatchFieldsConfig(t *testing.T, cityPath string) *config.City {
	t.Helper()
	cfg, err := loadCityConfigForEditFS(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		t.Fatalf("load city.toml: %v", err)
	}
	if len(cfg.Patches.Providers) != 1 || len(cfg.Patches.Agents) != 1 {
		t.Fatalf("patches = %+v, want one provider patch and one agent patch", cfg.Patches)
	}
	return cfg
}

// A provider patch PUT sets the fields its body carries and keeps every other
// field as written in the config file: command lines come from the file.
func TestAPIProviderPatchPutKeepsFieldsTheBodyCannotCarry(t *testing.T) {
	h := newCharCity(t, patchFieldsCity, nil)
	handler := newCommandLineFieldsHandler(t, h.cs)
	before := loadPatchFieldsConfig(t, h.cityPath).Patches.Providers[0]

	rec := serveAPIWrite(t, handler, http.MethodPut, "/v0/city/"+charCityName+"/patches/providers", `{"name":"custom","ready_delay_ms":250}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	after := loadPatchFieldsConfig(t, h.cityPath).Patches.Providers[0]
	if after.ReadyDelayMs == nil || *after.ReadyDelayMs != 250 {
		t.Fatalf("ReadyDelayMs = %v, want 250", after.ReadyDelayMs)
	}
	after.ReadyDelayMs = before.ReadyDelayMs
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("provider patch fields the body cannot carry changed:\nbefore: %+v\nafter:  %+v", before, after)
	}
}

// An agent patch PUT sets the fields its body carries and keeps every other
// field as written in the config file.
func TestAPIAgentPatchPutKeepsFieldsTheBodyCannotCarry(t *testing.T) {
	h := newCharCity(t, patchFieldsCity, nil)
	handler := newCommandLineFieldsHandler(t, h.cs)
	before := loadPatchFieldsConfig(t, h.cityPath).Patches.Agents[0]

	rec := serveAPIWrite(t, handler, http.MethodPut, "/v0/city/"+charCityName+"/patches/agents", `{"name":"worker","suspended":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	after := loadPatchFieldsConfig(t, h.cityPath).Patches.Agents[0]
	if after.Suspended == nil || !*after.Suspended {
		t.Fatalf("Suspended = %v, want true", after.Suspended)
	}
	after.Suspended = before.Suspended
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("agent patch fields the body cannot carry changed:\nbefore: %+v\nafter:  %+v", before, after)
	}
}

// For the fields its body does carry, a patch PUT stays a replace: one left out
// of the body is cleared, while the command line from the file stays.
func TestAPIPatchPutClearsAnOwnedFieldLeftOut(t *testing.T) {
	city := commandLineFieldsCity +
		"\n[[patches.providers]]\nname = \"custom\"\ncommand = \"custom-cli\"\nprompt_mode = \"flag\"\n"
	h := newCharCity(t, city, nil)
	handler := newCommandLineFieldsHandler(t, h.cs)

	rec := serveAPIWrite(t, handler, http.MethodPut, "/v0/city/"+charCityName+"/patches/providers", `{"name":"custom","ready_delay_ms":250}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	cfg, err := loadCityConfigForEditFS(fsys.OSFS{}, filepath.Join(h.cityPath, "city.toml"))
	if err != nil {
		t.Fatalf("load city.toml: %v", err)
	}
	got := cfg.Patches.Providers[0]
	if got.PromptMode != nil {
		t.Fatalf("PromptMode = %q, want cleared: the body owns it and left it out", *got.PromptMode)
	}
	if got.Command == nil || *got.Command != "custom-cli" {
		t.Fatalf("Command = %v, want custom-cli kept from the config file", got.Command)
	}
}

// A provider created over the API inherits its command line, so it must name
// a base: no base, or an empty one, is refused with a 422 naming body.base.
func TestAPIProviderCreateRequiresBase(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"absent", `{"name":"no-base"}`},
		{"empty", `{"name":"no-base","base":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCharCity(t, commandLineFieldsCity, nil)
			handler := newCommandLineFieldsHandler(t, h.cs)
			tomlPath := filepath.Join(h.cityPath, "city.toml")
			before, err := os.ReadFile(tomlPath)
			if err != nil {
				t.Fatal(err)
			}

			rec := serveAPIWrite(t, handler, http.MethodPost, "/v0/city/"+charCityName+"/providers", tc.body)

			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
			}
			var problem apiProblem
			if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
				t.Fatalf("decode problem body: %v; body=%s", err, rec.Body.String())
			}
			if !problem.namesBodyField("base") {
				t.Fatalf("problem does not name body.base: %s", rec.Body.String())
			}
			after, err := os.ReadFile(tomlPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("city.toml changed on a refused request")
			}
		})
	}
}

// A provider write over the API never leaves a provider without a command
// line: a base that is blank, or one that resolves to no command, is refused
// with a 422 naming body.base, and city.toml is unchanged. A good base still
// creates.
func TestAPIProviderWriteRefusesABaseWithNoCommand(t *testing.T) {
	city := "/v0/city/" + charCityName
	// "standalone" opts out of inheritance in the file and has no command;
	// "bare" has neither a command nor a base.
	withStandalone := commandLineFieldsCity + "\n[providers.standalone]\nbase = \"\"\n"
	withBare := commandLineFieldsCity + "\n[providers.bare]\ndisplay_name = \"Bare\"\n"
	for _, tc := range []struct {
		name, cityToml, method, path, body string
		want                               int
	}{
		{"create with a blank base", commandLineFieldsCity, http.MethodPost, city + "/providers", `{"name":"fresh","base":" "}`, http.StatusUnprocessableEntity},
		{"update to an empty base", commandLineFieldsCity, http.MethodPatch, city + "/provider/custom", `{"base":""}`, http.StatusUnprocessableEntity},
		{"update to a blank base", commandLineFieldsCity, http.MethodPatch, city + "/provider/custom", `{"base":" "}`, http.StatusUnprocessableEntity},
		{"create on a base with no command", withStandalone, http.MethodPost, city + "/providers", `{"name":"fresh","base":"provider:standalone"}`, http.StatusUnprocessableEntity},
		{"create on a base with no command and no base", withBare, http.MethodPost, city + "/providers", `{"name":"fresh","base":"provider:bare"}`, http.StatusUnprocessableEntity},
		{"create with a good base", commandLineFieldsCity, http.MethodPost, city + "/providers", `{"name":"fresh","base":"builtin:claude"}`, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCharCity(t, tc.cityToml, nil)
			handler := newCommandLineFieldsHandler(t, h.cs)
			tomlPath := filepath.Join(h.cityPath, "city.toml")
			before, err := os.ReadFile(tomlPath)
			if err != nil {
				t.Fatal(err)
			}

			rec := serveAPIWrite(t, handler, tc.method, tc.path, tc.body)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want != http.StatusUnprocessableEntity {
				return
			}
			var problem apiProblem
			if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
				t.Fatalf("decode problem body: %v; body=%s", err, rec.Body.String())
			}
			if !problem.namesBodyField("base") {
				t.Fatalf("problem does not name body.base: %s", rec.Body.String())
			}
			after, err := os.ReadFile(tomlPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("city.toml changed on a refused request:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

func TestAPIProviderKeptFieldsCreateAndUpdate(t *testing.T) {
	h := newCharCity(t, commandLineFieldsCity, nil)
	handler := newCommandLineFieldsHandler(t, h.cs)
	city := "/v0/city/" + charCityName

	rec := serveAPIWrite(t, handler, http.MethodPost, city+"/providers",
		`{"name":"planner","base":"builtin:claude","display_name":"Planner","option_defaults":{"permission_mode":"plan"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want %d; body=%s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	rec = serveAPIWrite(t, handler, http.MethodPatch, city+"/provider/planner",
		`{"display_name":"Planner II","ready_delay_ms":250,"options_schema_merge":"by_key","option_defaults":{"model":"sonnet"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}

	cfg, err := loadCityConfigForEditFS(fsys.OSFS{}, filepath.Join(h.cityPath, "city.toml"))
	if err != nil {
		t.Fatalf("load city.toml: %v", err)
	}
	spec, ok := cfg.Providers["planner"]
	if !ok {
		t.Fatalf("provider planner missing from city.toml; providers=%v", cfg.Providers)
	}
	if spec.Base == nil || *spec.Base != "builtin:claude" {
		t.Fatalf("Base = %#v, want builtin:claude", spec.Base)
	}
	if spec.DisplayName != "Planner II" {
		t.Fatalf("DisplayName = %q, want Planner II", spec.DisplayName)
	}
	if spec.ReadyDelayMs != 250 {
		t.Fatalf("ReadyDelayMs = %d, want 250", spec.ReadyDelayMs)
	}
	if spec.OptionsSchemaMerge != "by_key" {
		t.Fatalf("OptionsSchemaMerge = %q, want by_key", spec.OptionsSchemaMerge)
	}
	if spec.OptionDefaults["permission_mode"] != "plan" || spec.OptionDefaults["model"] != "sonnet" {
		t.Fatalf("OptionDefaults = %v, want permission_mode=plan and model=sonnet", spec.OptionDefaults)
	}
	if spec.Command != "" || len(spec.Args) != 0 || len(spec.Env) != 0 {
		t.Fatalf("provider carries a command line from the request: command=%q args=%v env=%v", spec.Command, spec.Args, spec.Env)
	}
}
