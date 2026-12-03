package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func parseSchema(t *testing.T, src string) *Schema {
	t.Helper()
	var s Schema
	if err := yaml.Unmarshal([]byte(src), &s); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return &s
}

func TestSchemaNullability(t *testing.T) {
	cases := []struct {
		name         string
		src          string
		wantType     string
		wantNullable bool
		wantGo       string
	}{
		{"3.0 nullable", "type: object\nnullable: true", "object", true, "map[string]interface{}"},
		{"3.1 type list", "type: [object, \"null\"]", "object", true, "map[string]interface{}"},
		{"3.1 type list, null first", "type: [\"null\", integer]", "integer", true, "int"},
		{"plain", "type: string", "string", false, "string"},
		{"bare null", "type: \"null\"", "null", true, "interface{}"},
		{"null-only list", "type: [\"null\"]", "null", true, "interface{}"},
		{"anyOf ref or null", "anyOf:\n  - $ref: '#/components/schemas/Foo'\n  - type: \"null\"", "", true, "*Foo"},
		{"oneOf null or ref", "oneOf:\n  - type: \"null\"\n  - $ref: '#/components/schemas/Foo'", "", true, "*Foo"},
		{"anyOf inline or null", "description: outer\nanyOf:\n  - type: integer\n  - type: \"null\"", "integer", true, "int"},
		{"allOf ref, 3.0 nullable", "allOf:\n  - $ref: '#/components/schemas/Foo'\nnullable: true", "", true, "*Foo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := parseSchema(t, tc.src)
			if s.Type != tc.wantType || s.Nullable != tc.wantNullable {
				t.Errorf("Type=%q Nullable=%v, want %q %v", s.Type, s.Nullable, tc.wantType, tc.wantNullable)
			}
			if got := goType(s); got != tc.wantGo {
				t.Errorf("goType = %q, want %q", got, tc.wantGo)
			}
			if s.Unsupported != "" {
				t.Errorf("Unsupported = %q, want none", s.Unsupported)
			}
		})
	}
}

func TestSchemaUnionKeepsOuterDescription(t *testing.T) {
	s := parseSchema(t, "description: outer\nanyOf:\n  - type: integer\n    description: inner\n  - type: \"null\"")
	if s.Description != "outer" {
		t.Errorf("Description = %q, want outer", s.Description)
	}
}

func TestSchemaUnsupported(t *testing.T) {
	for _, src := range []string{
		"type: [string, integer]",
		"oneOf:\n  - $ref: '#/components/schemas/A'\n  - $ref: '#/components/schemas/B'",
	} {
		s := parseSchema(t, src)
		if s.Unsupported == "" {
			t.Errorf("%q: Unsupported not set", src)
		}
		if got := goType(s); got != "interface{}" {
			t.Errorf("%q: goType = %q, want interface{}", src, got)
		}
	}
}

func TestSchemaAdditionalPropertiesBool(t *testing.T) {
	s := parseSchema(t, "type: object\nadditionalProperties: true")
	if s.AdditionalProperties != nil {
		t.Error("additionalProperties: true should not produce a typed value schema")
	}
	s = parseSchema(t, "type: object\nadditionalProperties:\n  type: string")
	if got := goType(s); got != "map[string]string" {
		t.Errorf("goType = %q, want map[string]string", got)
	}
}

func TestSpecEventsKey(t *testing.T) {
	hook := "  leg.ringing:\n    post:\n      requestBody:\n        content:\n          application/json:\n            schema:\n              type: object\n"
	cases := []struct {
		name    string
		src     string
		wantErr string
	}{
		{"3.1 webhooks", "openapi: 3.1.0\nwebhooks:\n" + hook, ""},
		{"3.0 x-webhooks", "openapi: 3.0.3\nx-webhooks:\n" + hook, ""},
		{"neither", "openapi: 3.1.0\n", "no webhooks"},
		{"both", "openapi: 3.1.0\nwebhooks:\n" + hook + "x-webhooks:\n" + hook, "both"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var spec openAPISpec
			if err := yaml.Unmarshal([]byte(tc.src), &spec); err != nil {
				t.Fatal(err)
			}
			wh, err := spec.events()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one mentioning %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || len(wh.keys) != 1 {
				t.Fatalf("events() = %v, %v; want leg.ringing", wh.keys, err)
			}
		})
	}
}

func TestCheckVersion(t *testing.T) {
	for _, v := range []string{"3.0.3", "3.1.0", "3.1.1"} {
		if err := checkVersion("openapi", v, "3", "0", "1"); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
	for _, v := range []string{"3.2.0", "4.0.0", "2.0", ""} {
		if err := checkVersion("openapi", v, "3", "0", "1"); err == nil {
			t.Errorf("%s: accepted", v)
		}
	}
}

const eventsFixture = `
webhooks:
  leg.disconnected:
    post:
      summary: Leg hung up
      requestBody:
        content:
          application/json:
            schema:
              allOf:
                - $ref: '#/components/schemas/WebhookEvent'
                - type: object
                  required: [leg_id]
                  properties:
                    leg_id:
                      type: string
                    sip_call_id:
                      type: string
                    quality:
                      type: [object, "null"]
                      properties:
                        mos_score:
                          type: number
                        outbound:
                          type: [object, "null"]
                          properties:
                            rtt_ms:
                              type: number
  room.created:
    post:
      requestBody:
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/RoomCreated'
components:
  schemas:
    RoomCreated:
      allOf:
        - $ref: '#/components/schemas/WebhookEvent'
        - type: object
          properties:
            room_id:
              type: string
`

func TestGenEvents(t *testing.T) {
	var spec openAPISpec
	if err := yaml.Unmarshal([]byte(eventsFixture), &spec); err != nil {
		t.Fatal(err)
	}
	out, err := genEvents(spec.Webhooks, spec.Components.Schemas.vals)
	if err != nil {
		t.Fatal(err)
	}
	src := string(out)
	for _, want := range []string{
		"type LegDisconnectedEvent struct",
		"LegID string `json:\"leg_id\"`",
		"SIPCallID string `json:\"sip_call_id,omitempty\"`",
		"Quality *struct",
		"Outbound *struct",
		"type RoomCreatedEvent struct",
		"RoomID string `json:\"room_id,omitempty\"`",
		"case EventRoomCreated:",
	} {
		if !strings.Contains(strings.Join(strings.Fields(src), " "), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("events.go missing %q\n%s", want, src)
		}
	}
}

func TestGenEventsRejectsUnreadablePayload(t *testing.T) {
	cases := map[string]string{
		"no POST":       "webhooks:\n  a.b:\n    get: {}\n",
		"no JSON body":  "webhooks:\n  a.b:\n    post:\n      requestBody:\n        content:\n          text/plain:\n            schema:\n              type: string\n",
		"undefined ref": "webhooks:\n  a.b:\n    post:\n      requestBody:\n        content:\n          application/json:\n            schema:\n              $ref: '#/components/schemas/Nope'\n",
		"unknown shape": "webhooks:\n  a.b:\n    post:\n      requestBody:\n        content:\n          application/json:\n            schema:\n              type: string\n",
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			var spec openAPISpec
			if err := yaml.Unmarshal([]byte(src), &spec); err != nil {
				t.Fatal(err)
			}
			if _, err := genEvents(spec.Webhooks, spec.Components.Schemas.vals); err == nil || !strings.Contains(err.Error(), `"a.b"`) {
				t.Errorf("err = %v, want one naming the webhook", err)
			}
		})
	}
}

func parsePaths(t *testing.T, src string) orderedPaths {
	t.Helper()
	var spec openAPISpec
	if err := yaml.Unmarshal([]byte(src), &spec); err != nil {
		t.Fatal(err)
	}
	return spec.Paths
}

func TestExtractOpsStrict(t *testing.T) {
	cases := map[string]struct {
		src     string
		wantErr string
	}{
		"unrouted tag": {
			"paths:\n  /things:\n    get:\n      operationId: listThings\n      tags: [Things]\n",
			`tag "Things"`,
		},
		"untagged": {
			"paths:\n  /things:\n    get:\n      operationId: listThings\n",
			"no tags",
		},
		"no operationId": {
			"paths:\n  /legs:\n    get:\n      tags: [Legs]\n",
			"no operationId",
		},
		"inline request body": {
			"paths:\n  /legs:\n    post:\n      operationId: makeLeg\n      tags: [Legs]\n      requestBody:\n        content:\n          application/json:\n            schema:\n              type: object\n",
			"request body",
		},
		"inline response": {
			"paths:\n  /legs:\n    get:\n      operationId: legCount\n      tags: [Legs]\n      responses:\n        '200':\n          content:\n            application/json:\n              schema:\n                type: object\n",
			"200 response",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := extractOps(parsePaths(t, tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
}

func TestExtractOpsIgnoredTag(t *testing.T) {
	ops, err := extractOps(parsePaths(t, "paths:\n  /metrics:\n    get:\n      operationId: scrapeMetrics\n      tags: [Observability]\n"))
	if err != nil || len(ops) != 0 {
		t.Errorf("ops=%v err=%v, want the ignored tag skipped", ops, err)
	}
}

func TestPathItemRejectsUnmodelledMethod(t *testing.T) {
	var spec openAPISpec
	err := yaml.Unmarshal([]byte("paths:\n  /legs:\n    head:\n      operationId: headLegs\n"), &spec)
	if err == nil || !strings.Contains(err.Error(), "HEAD") {
		t.Errorf("err = %v, want HEAD rejected", err)
	}
}

// voiceBlenderSpecs locates the VoiceBlender specs the SDK is generated from:
// $VOICEBLENDER, else the sibling checkout make generate uses.
func voiceBlenderSpecs(t *testing.T) (string, string) {
	t.Helper()
	root := os.Getenv("VOICEBLENDER")
	if root == "" {
		root = filepath.Join("..", "..", "..", "VoiceBlender")
	}
	openapi := filepath.Join(root, "openapi.yaml")
	if _, err := os.Stat(openapi); err != nil {
		t.Skipf("VoiceBlender spec not found at %s (set VOICEBLENDER)", openapi)
	}
	return openapi, filepath.Join(root, "asyncapi.yaml")
}

func TestRunAgainstVoiceBlenderSpec(t *testing.T) {
	openapi, asyncapi := voiceBlenderSpecs(t)
	out := t.TempDir()
	if err := run(openapi, asyncapi, out); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"models.go", "requests.go", "responses.go", "events.go", "vsi.go"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Errorf("%s not written: %v", f, err)
		}
	}
	for _, f := range tagFile {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Errorf("%s not written: %v", f, err)
		}
	}

	raw, err := os.ReadFile(openapi)
	if err != nil {
		t.Fatal(err)
	}
	var spec openAPISpec
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	hooks, err := spec.events()
	if err != nil {
		t.Fatal(err)
	}
	events, err := os.ReadFile(filepath.Join(out, "events.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range hooks.keys {
		if !strings.Contains(string(events), "type "+eventTypeName(name)+" struct") {
			t.Errorf("events.go has no struct for webhook %q", name)
		}
	}
}

// TestRunFailsOnSpecDrift mutates the real spec the ways that used to slip
// through unnoticed and checks each now stops generation, writing nothing.
func TestRunFailsOnSpecDrift(t *testing.T) {
	openapi, asyncapi := voiceBlenderSpecs(t)
	raw, err := os.ReadFile(openapi)
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	cases := []struct {
		name    string
		mutate  func(string) string
		wantErr string
	}{
		{"renamed operationId", func(s string) string {
			return strings.Replace(s, "operationId: deleteLeg\n", "operationId: hangupLeg\n", 1)
		}, `methodNameOverrides["deleteLeg"]`},
		{"webhooks section renamed", func(s string) string {
			return strings.Replace(s, "\nwebhooks:\n", "\nx-events:\n", 1)
		}, "no webhooks"},
		{"unsupported version", func(s string) string {
			return strings.Replace(s, "openapi: 3.1.0", "openapi: 3.2.0", 1)
		}, "not supported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate(src)
			if mutated == src {
				t.Fatal("mutation did not apply; update the test for the current spec")
			}
			path := filepath.Join(t.TempDir(), "openapi.yaml")
			if err := os.WriteFile(path, []byte(mutated), 0o644); err != nil {
				t.Fatal(err)
			}
			out := t.TempDir()
			err := run(path, asyncapi, out)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.wantErr)
			}
			if entries, _ := os.ReadDir(out); len(entries) != 0 {
				t.Errorf("run wrote %d files despite failing", len(entries))
			}
		})
	}
}
