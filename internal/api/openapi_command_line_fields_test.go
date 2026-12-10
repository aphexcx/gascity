package api

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
)

// commandLineFieldNames is the one list of request-body property names that
// would let an API write decide a process's command, arguments, environment or
// working directory. Command lines come from gc init and the config file on
// disk, not from a request, so no mutation body in the spec may carry one.
// The names are the config keys with that meaning on providers, agents and
// orders.
var commandLineFieldNames = map[string]bool{
	"start_command":              true,
	"resume_command":             true,
	"command":                    true,
	"acp_command":                true,
	"args":                       true,
	"acp_args":                   true,
	"args_append":                true,
	"print_args":                 true,
	"prompt_flag":                true,
	"resume_flag":                true,
	"session_id_flag":            true,
	"fork_flag":                  true,
	"permission_modes":           true,
	"options_schema":             true,
	"env":                        true,
	"env_remove":                 true,
	"upstream_env":               true,
	"path_check":                 true,
	"work_dir":                   true,
	"pre_start":                  true,
	"pre_start_append":           true,
	"session_setup":              true,
	"session_setup_append":       true,
	"session_setup_script":       true,
	"session_live":               true,
	"session_live_append":        true,
	"install_agent_hooks":        true,
	"install_agent_hooks_append": true,
	"on_boot":                    true,
	"on_death":                   true,
	"scale_check":                true,
	"work_query":                 true,
	"sling_query":                true,
	"exec":                       true,
}

// TestMutationBodiesCarryNoCommandLineFields reads the generated OpenAPI
// document and fails when any POST, PUT, PATCH or DELETE request body, at any
// depth, declares a property named in commandLineFieldNames.
func TestMutationBodiesCarryNoCommandLineFields(t *testing.T) {
	raw, err := os.ReadFile("openapi.json")
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}
	var doc struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode openapi.json: %v", err)
	}

	var found []string
	mutations := 0
	for path, ops := range doc.Paths {
		for method, rawOp := range ops {
			switch method {
			case "post", "put", "patch", "delete":
			default:
				continue
			}
			mutations++
			var op struct {
				RequestBody struct {
					Content map[string]struct {
						Schema map[string]any `json:"schema"`
					} `json:"content"`
				} `json:"requestBody"`
			}
			if err := json.Unmarshal(rawOp, &op); err != nil {
				t.Fatalf("decode %s %s: %v", strings.ToUpper(method), path, err)
			}
			media, ok := op.RequestBody.Content["application/json"]
			if !ok {
				continue
			}
			walkSchemaProperties(doc.Components.Schemas, media.Schema, "body", map[string]bool{}, func(location, name string) {
				if commandLineFieldNames[name] {
					found = append(found, strings.ToUpper(method)+" "+path+" "+location)
				}
			})
		}
	}
	if mutations == 0 {
		t.Fatal("openapi.json declares no mutation routes; the document did not load as expected")
	}
	sort.Strings(found)
	if len(found) > 0 {
		t.Fatalf("mutation bodies declare command-line fields (command lines come from the config file, not from a request):\n  %s",
			strings.Join(found, "\n  "))
	}
}

// walkSchemaProperties calls visit for every property name reachable from
// schema, resolving component references once each.
func walkSchemaProperties(schemas map[string]map[string]any, schema map[string]any, location string, seen map[string]bool, visit func(location, name string)) {
	if schema == nil {
		return
	}
	if ref, ok := schema["$ref"].(string); ok {
		name := ref[strings.LastIndex(ref, "/")+1:]
		if seen[name] {
			return
		}
		seen[name] = true
		walkSchemaProperties(schemas, schemas[name], location, seen, visit)
		return
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		for name, sub := range props {
			visit(location+"."+name, name)
			if subSchema, ok := sub.(map[string]any); ok {
				walkSchemaProperties(schemas, subSchema, location+"."+name, seen, visit)
			}
		}
	}
	for _, key := range []string{"items", "additionalProperties"} {
		if sub, ok := schema[key].(map[string]any); ok {
			walkSchemaProperties(schemas, sub, location, seen, visit)
		}
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		if list, ok := schema[key].([]any); ok {
			for _, item := range list {
				if sub, ok := item.(map[string]any); ok {
					walkSchemaProperties(schemas, sub, location, seen, visit)
				}
			}
		}
	}
}
