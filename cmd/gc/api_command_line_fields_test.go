package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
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
