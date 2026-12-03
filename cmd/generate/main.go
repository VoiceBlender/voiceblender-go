// Command generate reads VoiceBlender's openapi.yaml and writes Go source
// files into the library root:
//
//   - models.go    — Leg, Room, Webhook structs + LegType/LegState/WebhookEventType enums
//   - requests.go  — every component schema not owned by another file below
//   - responses.go — StatusResponse
//   - events.go    — typed event structs from webhooks (x-webhooks in 3.0) + ParseEvent dispatcher
//   - instance.go  — Client methods for /drain
//   - legs.go      — Client methods for /legs endpoints
//   - rooms.go     — Client methods for /rooms endpoints
//   - webrtc.go    — Client methods for /webrtc endpoints
//   - trunks.go    — Client methods for /sip/trunks endpoints
//   - registrations.go — Client methods for /sip/registrations endpoints
//
// PlaybackRequest (url/tone mutual exclusion + custom MarshalJSON) is kept in
// the hand-maintained playback.go and is not touched by this tool.
//
// Non-spec response types (AddLegResponse, ICECandidatesResponse,
// WebRTCOfferResponse) are kept in the hand-maintained responses_extra.go.
//
// Usage:
//
//	go run . -openapi /path/to/openapi.yaml -out /path/to/voice_v2-go
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/format"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ── YAML model ────────────────────────────────────────────────────────────────

// orderedProps unmarshals a YAML mapping while preserving document key order.
type orderedProps struct {
	keys []string
	vals map[string]*Schema
}

func (op *orderedProps) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("expected mapping node, got %v", n.Kind)
	}
	op.vals = make(map[string]*Schema)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		var v Schema
		if err := n.Content[i+1].Decode(&v); err != nil {
			return fmt.Errorf("property %q: %w", k, err)
		}
		op.keys = append(op.keys, k)
		op.vals[k] = &v
	}
	return nil
}

// Schema represents an OpenAPI Schema Object. It accepts both the 3.0 and
// the 3.1 spelling of nullability (see UnmarshalYAML), normalising them to
// Type plus Nullable so the generators only deal with one form.
type Schema struct {
	Type                 string
	Properties           orderedProps
	Required             []string
	Enum                 []string
	Items                *Schema
	Ref                  string
	AllOf                []*Schema
	AdditionalProperties *Schema
	Description          string
	Format               string
	Nullable             bool
	// Unsupported names a construct with no single Go type (several non-null
	// types, a oneOf of several schemas); the schema renders as untyped.
	Unsupported string
}

// rawSchema is the on-disk shape of a Schema Object before normalisation.
type rawSchema struct {
	Type                 yaml.Node    `yaml:"type"`
	Properties           orderedProps `yaml:"properties"`
	Required             []string     `yaml:"required"`
	Enum                 []yaml.Node  `yaml:"enum"`
	Items                *Schema      `yaml:"items"`
	Ref                  string       `yaml:"$ref"`
	AllOf                []*Schema    `yaml:"allOf"`
	AnyOf                []*Schema    `yaml:"anyOf"`
	OneOf                []*Schema    `yaml:"oneOf"`
	AdditionalProperties yaml.Node    `yaml:"additionalProperties"`
	Description          string       `yaml:"description"`
	Format               string       `yaml:"format"`
	Nullable             bool         `yaml:"nullable"`
}

// UnmarshalYAML normalises the forms OpenAPI 3.0 and 3.1 use for the same
// thing:
//
//   - type: [object, "null"] (3.1)            → Type "object", Nullable
//   - type: object, nullable: true (3.0)      → Type "object", Nullable
//   - anyOf/oneOf: [{$ref: X}, {type: null}]  → AllOf [{$ref: X}], Nullable
//   - additionalProperties: true|false        → nil (an untyped map)
//
// A schema that is only type: "null" keeps Type "null".
//
// Anything it cannot represent as one Go type (several non-null types, a
// oneOf of several schemas) is left with an empty Type, which every type
// mapper renders as an untyped value, and is reported by schemaProblems.
func (s *Schema) UnmarshalYAML(n *yaml.Node) error {
	var r rawSchema
	if err := n.Decode(&r); err != nil {
		return err
	}
	*s = Schema{
		Properties:  r.Properties,
		Required:    r.Required,
		Items:       r.Items,
		Ref:         r.Ref,
		AllOf:       r.AllOf,
		Description: r.Description,
		Format:      r.Format,
		Nullable:    r.Nullable,
	}

	switch r.Type.Kind {
	case 0:
	case yaml.ScalarNode:
		// A bare "null" stays a type of its own: genVSI reads it as "no payload".
		s.Type = r.Type.Value
		s.Nullable = s.Nullable || s.Type == "null"
	case yaml.SequenceNode:
		var types []string
		for _, t := range r.Type.Content {
			if t.Value == "null" {
				s.Nullable = true
				continue
			}
			types = append(types, t.Value)
		}
		switch len(types) {
		case 1:
			s.Type = types[0]
		case 0:
			s.Type = "null"
		default:
			s.Unsupported = "type: [" + strings.Join(types, ", ") + "]"
		}
	default:
		return fmt.Errorf("line %d: type must be a string or a list of strings", r.Type.Line)
	}

	for _, e := range r.Enum {
		if e.Kind != yaml.ScalarNode || e.Tag == "!!null" {
			continue
		}
		s.Enum = append(s.Enum, e.Value)
	}

	if r.AdditionalProperties.Kind == yaml.MappingNode {
		var ap Schema
		if err := r.AdditionalProperties.Decode(&ap); err != nil {
			return fmt.Errorf("additionalProperties: %w", err)
		}
		s.AdditionalProperties = &ap
	}

	for _, union := range [][]*Schema{r.AnyOf, r.OneOf} {
		if len(union) == 0 {
			continue
		}
		var branches []*Schema
		for _, b := range union {
			if b.Type == "null" {
				s.Nullable = true
				continue
			}
			branches = append(branches, b)
		}
		if len(branches) != 1 {
			s.Unsupported = fmt.Sprintf("a union of %d schemas", len(branches))
			continue
		}
		b := branches[0]
		if b.Ref != "" {
			s.AllOf = append(s.AllOf, &Schema{Ref: b.Ref})
			continue
		}
		desc, nullable := s.Description, s.Nullable
		*s = *b
		if desc != "" {
			s.Description = desc
		}
		s.Nullable = s.Nullable || nullable
	}
	return nil
}

// ── Path/Operation YAML types ────────────────────────────────────────────────

// PathItem represents an OpenAPI Path Item Object.
type PathItem struct {
	Get    *Operation `yaml:"get"`
	Post   *Operation `yaml:"post"`
	Put    *Operation `yaml:"put"`
	Patch  *Operation `yaml:"patch"`
	Delete *Operation `yaml:"delete"`
}

// unmodelledMethods are Path Item keys that hold an operation PathItem has no
// field for; decoding one would drop the operation without a trace.
var unmodelledMethods = map[string]bool{"head": true, "options": true, "trace": true, "query": true}

func (p *PathItem) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if k := n.Content[i].Value; unmodelledMethods[k] {
				return fmt.Errorf("%s operations are not supported by cmd/generate", strings.ToUpper(k))
			}
		}
	}
	type plain PathItem
	return n.Decode((*plain)(p))
}

// Operation represents an OpenAPI Operation Object.
type Operation struct {
	OperationID string                 `yaml:"operationId"`
	Summary     string                 `yaml:"summary"`
	Tags        []string               `yaml:"tags"`
	RequestBody *OpRequestBody         `yaml:"requestBody"`
	Responses   map[string]*OpResponse `yaml:"responses"`
}

// OpRequestBody represents an OpenAPI Request Body Object.
type OpRequestBody struct {
	Content map[string]*OpMedia `yaml:"content"`
}

// OpMedia represents an OpenAPI Media Type Object.
type OpMedia struct {
	Schema *Schema `yaml:"schema"`
}

// OpResponse represents an OpenAPI Response Object.
type OpResponse struct {
	Content map[string]*OpMedia `yaml:"content"`
}

// orderedPaths unmarshals the paths mapping while preserving document order.
type orderedPaths struct {
	keys []string
	vals map[string]*PathItem
}

func (op *orderedPaths) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("expected mapping node for paths, got %v", n.Kind)
	}
	op.vals = make(map[string]*PathItem)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		var v PathItem
		if err := n.Content[i+1].Decode(&v); err != nil {
			return fmt.Errorf("path %q: %w", k, err)
		}
		op.keys = append(op.keys, k)
		op.vals[k] = &v
	}
	return nil
}

// orderedSchemas unmarshals components.schemas while preserving document order,
// so generated type declarations follow the order of the spec.
type orderedSchemas struct {
	keys []string
	vals map[string]*Schema
}

func (os *orderedSchemas) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("expected mapping node for schemas, got %v", n.Kind)
	}
	os.vals = make(map[string]*Schema)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		var v Schema
		if err := n.Content[i+1].Decode(&v); err != nil {
			return fmt.Errorf("schema %q: %w", k, err)
		}
		os.keys = append(os.keys, k)
		os.vals[k] = &v
	}
	return nil
}

// orderedWebhooks unmarshals webhooks / x-webhooks preserving document order.
type orderedWebhooks struct {
	keys []string
	vals map[string]*PathItem
}

func (ow *orderedWebhooks) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("expected mapping node for webhooks, got %v", n.Kind)
	}
	ow.vals = make(map[string]*PathItem)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		var v PathItem
		if err := n.Content[i+1].Decode(&v); err != nil {
			return fmt.Errorf("webhook %q: %w", k, err)
		}
		ow.keys = append(ow.keys, k)
		ow.vals[k] = &v
	}
	return nil
}

type openAPISpec struct {
	OpenAPI    string          `yaml:"openapi"`
	Paths      orderedPaths    `yaml:"paths"`
	Webhooks   orderedWebhooks `yaml:"webhooks"`
	XWebhooks  orderedWebhooks `yaml:"x-webhooks"`
	Components struct {
		Schemas orderedSchemas `yaml:"schemas"`
	} `yaml:"components"`
}

// events returns the event payloads: OpenAPI 3.1's native webhooks, or the
// x-webhooks extension a 3.0 spec carries them in. A spec with neither is an
// error rather than an empty events.go.
func (s *openAPISpec) events() (orderedWebhooks, error) {
	switch {
	case len(s.Webhooks.keys) > 0 && len(s.XWebhooks.keys) > 0:
		return orderedWebhooks{}, fmt.Errorf("spec has both webhooks and x-webhooks; expected one")
	case len(s.Webhooks.keys) > 0:
		return s.Webhooks, nil
	case len(s.XWebhooks.keys) > 0:
		return s.XWebhooks, nil
	}
	return orderedWebhooks{}, fmt.Errorf("spec has no webhooks (or x-webhooks); refusing to generate an empty events.go")
}

// checkVersion rejects spec versions this generator was not written for, so a
// format change fails loudly instead of being half-read.
func checkVersion(kind, version, wantMajor string, minors ...string) error {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 || parts[0] != wantMajor {
		return fmt.Errorf("%s version %q is not supported (want %s.x)", kind, version, wantMajor)
	}
	for _, m := range minors {
		if parts[1] == m {
			return nil
		}
	}
	return fmt.Errorf("%s version %q is not supported (want %s.{%s}); teach cmd/generate the new format first",
		kind, version, wantMajor, strings.Join(minors, ","))
}

// ── AsyncAPI 3.0 model ────────────────────────────────────────────────────────
//
// Only the parts of the spec we actually use for VSI command generation are
// modelled here: channels (just to walk message refs), operations (recv_* are
// the client-callable commands), and the per-message envelope schemas under
// components.messages.

// orderedAAOperations preserves the order of operations: <name> entries.
type orderedAAOperations struct {
	keys []string
	vals map[string]*aaOperation
}

func (oo *orderedAAOperations) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("expected mapping node for operations, got %v", n.Kind)
	}
	oo.vals = make(map[string]*aaOperation)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		var v aaOperation
		if err := n.Content[i+1].Decode(&v); err != nil {
			return fmt.Errorf("operation %q: %w", k, err)
		}
		oo.keys = append(oo.keys, k)
		oo.vals[k] = &v
	}
	return nil
}

type asyncAPISpec struct {
	AsyncAPI   string                `yaml:"asyncapi"`
	Channels   map[string]*aaChannel `yaml:"channels"`
	Operations orderedAAOperations   `yaml:"operations"`
	Components struct {
		Messages map[string]*aaMessage `yaml:"messages"`
		Schemas  map[string]*Schema    `yaml:"schemas"`
	} `yaml:"components"`
}

// aaChannel holds the messages map for one channel. The channel hop is purely
// organisational — each entry is a $ref into components.messages — but we
// need it because reply message refs in operations point at the channel
// (e.g. #/channels/vsi/messages/list_legs.result), not directly at components.
type aaChannel struct {
	Address  string            `yaml:"address"`
	Messages map[string]*aaRef `yaml:"messages"`
}

// aaRef is a single-field $ref wrapper.
type aaRef struct {
	Ref string `yaml:"$ref"`
}

// aaOperation models a `send_*` (server→client event) or `recv_*`
// (client→server command) operation.
type aaOperation struct {
	Action   string   `yaml:"action"` // "send" | "receive"
	Channel  *aaRef   `yaml:"channel"`
	Summary  string   `yaml:"summary"`
	Messages []*aaRef `yaml:"messages"`
	Reply    *aaReply `yaml:"reply"`
}

// aaReply is the operation's reply field; for recv_* it lists `<cmd>.result`
// and `error` messages.
type aaReply struct {
	Channel  *aaRef   `yaml:"channel"`
	Messages []*aaRef `yaml:"messages"`
}

// aaMessage is a components.messages.<name> entry. Payload is the JSON Schema
// of the wire frame (with `type`, `request_id`, and `payload`/`data`).
type aaMessage struct {
	Name    string  `yaml:"name"`
	Title   string  `yaml:"title"`
	Summary string  `yaml:"summary"`
	Payload *Schema `yaml:"payload"`
}

// refTail returns the last segment of a $ref path (e.g.
// "#/components/messages/send_leg_rtt" → "send_leg_rtt"). It also returns
// false when the ref is cross-file (e.g. "openapi.yaml#/...") because the
// referenced type lives outside this spec and we cannot resolve it locally.
func refTail(ref string) (string, bool) {
	if ref == "" {
		return "", false
	}
	// Cross-file refs (containing a path before the '#') we cannot resolve.
	if i := strings.Index(ref, "#"); i > 0 {
		return "", false
	}
	if strings.HasPrefix(ref, "#/") {
		ref = ref[2:]
	}
	parts := strings.Split(ref, "/")
	return parts[len(parts)-1], true
}

// ── Reference collection ──────────────────────────────────────────────────────

// collectRefs walks a schema tree and records every same-file $ref target name
// it finds. Cross-file refs are skipped (refTail reports them as unresolvable).
func collectRefs(s *Schema, out map[string]bool) {
	if s == nil {
		return
	}
	if s.Ref != "" {
		if name, ok := refTail(s.Ref); ok {
			out[name] = true
		}
	}
	for _, k := range s.Properties.keys {
		collectRefs(s.Properties.vals[k], out)
	}
	collectRefs(s.Items, out)
	collectRefs(s.AdditionalProperties, out)
	for _, a := range s.AllOf {
		collectRefs(a, out)
	}
}

// collectOpRefs records refs from an operation's request body and responses.
func collectOpRefs(op *Operation, out map[string]bool) {
	if op == nil {
		return
	}
	if op.RequestBody != nil {
		for _, media := range op.RequestBody.Content {
			if media != nil {
				collectRefs(media.Schema, out)
			}
		}
	}
	for _, resp := range op.Responses {
		if resp == nil {
			continue
		}
		for _, media := range resp.Content {
			if media != nil {
				collectRefs(media.Schema, out)
			}
		}
	}
}

// collectPathItemRefs records refs from every operation on a path item.
func collectPathItemRefs(item *PathItem, out map[string]bool) {
	if item == nil {
		return
	}
	for _, op := range []*Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
		collectOpRefs(op, out)
	}
}

// specRefs returns every schema name referenced anywhere in the spec: from
// component schemas, path operations, and x-webhooks payloads.
func specRefs(spec *openAPISpec) map[string]bool {
	refs := map[string]bool{}
	for _, name := range spec.Components.Schemas.keys {
		collectRefs(spec.Components.Schemas.vals[name], refs)
	}
	for _, p := range spec.Paths.keys {
		collectPathItemRefs(spec.Paths.vals[p], refs)
	}
	for _, wh := range []orderedWebhooks{spec.Webhooks, spec.XWebhooks} {
		for _, w := range wh.keys {
			collectPathItemRefs(wh.vals[w], refs)
		}
	}
	return refs
}

// ── Naming helpers ────────────────────────────────────────────────────────────

// abbrevs maps lowercase word segments to idiomatic Go uppercase abbreviations.
var abbrevs = map[string]string{
	"id": "ID", "url": "URL", "uri": "URI", "sdp": "SDP",
	"tts": "TTS", "stt": "STT", "dtmf": "DTMF", "sip": "SIP",
	"api": "API", "s3": "S3", "ice": "ICE", "rtc": "RTC",
	"webrtc": "WebRTC", "amd": "AMD", "rtt": "RTT", "vsi": "VSI",
}

// toCamel converts snake_case or camelCase to idiomatic Go CamelCase.
func toCamel(s string) string {
	// Insert underscores before uppercase letters to normalise camelCase input.
	var norm strings.Builder
	for i, c := range s {
		if i > 0 && c >= 'A' && c <= 'Z' {
			norm.WriteByte('_')
		}
		norm.WriteRune(c)
	}
	parts := strings.Split(strings.ToLower(norm.String()), "_")
	var b strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		if up, ok := abbrevs[p]; ok {
			b.WriteString(up)
		} else {
			b.WriteString(strings.ToUpper(p[:1]) + p[1:])
		}
	}
	return b.String()
}

// deref extracts the bare type name from a $ref like '#/components/schemas/Leg'.
func deref(ref string) string {
	parts := strings.Split(ref, "/")
	return parts[len(parts)-1]
}

// ── Per-schema customisations ─────────────────────────────────────────────────

// typeRenames maps OpenAPI schema names to different Go type names.
var typeRenames = map[string]string{
	"RoomCreateRequest": "CreateRoomRequest",
	// The Error schema is the body of every 4xx/5xx response; the
	// hand-maintained errors.go already models it as APIError (same JSON
	// fields, plus the status code), so refs resolve to that type.
	"Error": "APIError",
}

// fieldNameOverrides: schemaName → propName → Go field name.
var fieldNameOverrides = map[string]map[string]string{}

// fieldTypeOverrides: schemaName → propName → Go type string (overrides computed type).
var fieldTypeOverrides = map[string]map[string]string{
	// ICECandidateInit mirrors webrtc.ICECandidateInit with pointer fields for
	// optional WebRTC parameters. usernameFragment is a standard WebRTC field
	// not present in the VoiceBlender spec but required for full ICE support.
	"ICECandidateInit": {
		"sdpMid":           "*string",
		"sdpMLineIndex":    "*uint16",
		"usernameFragment": "*string",
	},
	// auth is an inline object schema; surface it as the extracted *SIPAuth type.
	// amd and the boolean tri-state fields need pointer types so callers can
	// distinguish "unset / use server default" from an explicit zero value.
	"CreateLegRequest": {
		"auth":             "*SIPAuth",
		"amd":              "*AMDParams",
		"accept_dtmf":      "*bool",
		"speech_detection": "*bool",
	},
	"AnswerLegRequest": {
		"speech_detection": "*bool",
	},
	// All three AddLegRequest booleans are tri-state: "Omit to leave current
	// state untouched" — so callers need to distinguish unset from an explicit
	// false.
	"AddLegRequest": {
		"mute":        "*bool",
		"deaf":        "*bool",
		"accept_dtmf": "*bool",
	},
	// settings is a deeply nested JSON object (not flat string map).
	"DeepgramAgentRequest": {
		"settings": "json.RawMessage",
	},
}

// handWrittenTypes are Go types that live in the hand-maintained files
// (playback.go, responses_extra.go, errors.go, client.go, events_stream.go).
// A spec ref resolving to one of these is already satisfied, so no placeholder
// alias is emitted for it.
var handWrittenTypes = map[string]bool{
	"PlaybackRequest":       true, // playback.go
	"PlaybackResponse":      true, // responses_extra.go
	"TTSResponse":           true, // responses_extra.go
	"RecordingResponse":     true, // responses_extra.go
	"AddLegResponse":        true, // responses_extra.go
	"ICECandidatesResponse": true, // responses_extra.go
	"WebRTCOfferResponse":   true, // responses_extra.go
	"APIError":              true, // errors.go
}

// schemasEmittedElsewhere are component schemas that genRequests must not
// emit because another pass (or a hand-maintained file) already declares the
// Go type. Everything else in components.schemas is emitted verbatim, so a
// schema added to the spec needs no change here.
var schemasEmittedElsewhere = map[string]bool{
	"Leg":              true, // models.go, with the client back-reference
	"Room":             true, // models.go, with the client back-reference
	"WebhookEventType": true, // models.go, as a string enum
	"WebhookEvent":     true, // events.go, as the Event base struct
	"StatusResponse":   true, // responses.go
	"PlaybackRequest":  true, // hand-maintained playback.go (custom MarshalJSON)
	"ICECandidateInit": true, // hardcoded below to add usernameFragment
	"Error":            true, // errors.go declares APIError for the error body
}

// enumTypeRefs: schemaName → propName → Go enum type name.
// When a struct property carries an inline enum, its Go field uses this type.
var enumTypeRefs = map[string]map[string]string{
	"Leg": {
		"type":  "LegType",
		"state": "LegState",
	},
}

// goTypeName returns the Go type name for a schema name. AsyncAPI uses
// lowerCamelCase schema names (rttPayload, vsiStatusResponse, …) which we
// need to convert to idiomatic Go via toCamel; OpenAPI schemas are already
// CamelCased and pass through.
func goTypeName(name string) string {
	if r, ok := typeRenames[name]; ok {
		return r
	}
	if name != "" && name[0] >= 'a' && name[0] <= 'z' {
		return toCamel(name)
	}
	return name
}

// goType converts a Schema to its Go type string.
func goType(s *Schema) string {
	if s == nil {
		return "interface{}"
	}
	if s.Ref != "" {
		return goTypeName(deref(s.Ref))
	}
	// A $ref wrapped in allOf is the OpenAPI 3.0 idiom for "this ref, plus a
	// description or a nullable marker" (a sibling of $ref is otherwise
	// ignored). Resolve to the referenced type, as a pointer when nullable so
	// callers can tell null from the zero value.
	for _, part := range s.AllOf {
		if part.Ref == "" {
			continue
		}
		t := goTypeName(deref(part.Ref))
		if s.Nullable {
			t = "*" + t
		}
		return t
	}
	switch s.Type {
	case "string":
		return "string"
	case "integer":
		return "int"
	case "boolean":
		return "bool"
	case "number":
		return "float64"
	case "array":
		if s.Items != nil {
			return "[]" + goType(s.Items)
		}
		return "[]interface{}"
	case "object":
		if s.AdditionalProperties != nil {
			return "map[string]" + goType(s.AdditionalProperties)
		}
		return "map[string]interface{}"
	}
	return "interface{}"
}

// ── Code generation ───────────────────────────────────────────────────────────

const generatedHeader = "// Code generated by cmd/generate from openapi.yaml. DO NOT EDIT.\n\n"

// composeFile assembles a generated file from a header, the package clause,
// and body. Only the imports the body actually references are emitted — which
// of them are needed depends on the spec (models.go, for one, imports
// encoding/json only when the spec has a dangling $ref to alias), and an
// unused import does not compile.
func composeFile(header string, body []byte, imports ...string) []byte {
	var b bytes.Buffer
	b.WriteString(header)
	b.WriteString("package voiceblender\n\n")

	var used []string
	for _, imp := range imports {
		pkg := imp[strings.LastIndex(imp, "/")+1:]
		if bytes.Contains(body, []byte(pkg+".")) {
			used = append(used, imp)
		}
	}
	switch len(used) {
	case 0:
	case 1:
		fmt.Fprintf(&b, "import %q\n\n", used[0])
	default:
		b.WriteString("import (\n")
		for _, imp := range used {
			fmt.Fprintf(&b, "\t%q\n", imp)
		}
		b.WriteString(")\n\n")
	}

	b.Write(body)
	return b.Bytes()
}

// ensurePeriod appends a period to s if it does not already end with one.
func ensurePeriod(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	if s[len(s)-1] != '.' {
		return s + "."
	}
	return s
}

// splitWords splits a Go type name into words, keeping acronym runs together:
// "CreateLegRequest" → [Create Leg Request], "SIPRECStreamView" → [SIPREC
// Stream View]. A word starts at an uppercase letter that either follows a
// lowercase one or begins a new word after an acronym (upper, upper, lower).
func splitWords(name string) []string {
	var words []string
	start := 0
	for i := 1; i < len(name); i++ {
		if name[i] < 'A' || name[i] > 'Z' {
			continue
		}
		prev := name[i-1]
		afterLower := prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9'
		endOfAcronym := prev >= 'A' && prev <= 'Z' &&
			i+1 < len(name) && name[i+1] >= 'a' && name[i+1] <= 'z'
		if afterLower || endOfAcronym {
			words = append(words, name[start:i])
			start = i
		}
	}
	return append(words, name[start:])
}

// descFromName derives a fallback godoc description from a Go type name:
// "CreateLegRequest" → "is a create leg request." Acronyms keep their case, so
// "SIPRECStreamView" → "is a SIPREC stream view."
func descFromName(name string) string {
	words := splitWords(name)
	out := make([]string, len(words))
	for i, w := range words {
		if lower := strings.ToLower(w); lower != w && strings.ToUpper(w) == w {
			out[i] = w // all-caps acronym: leave as is
		} else {
			out[i] = strings.ToLower(w)
		}
	}
	return "is a " + strings.Join(out, " ") + "."
}

func genEnum(b *bytes.Buffer, typeName, constPrefix, description string, values []string) {
	fmt.Fprintf(b, "// %s %s\n", typeName, ensurePeriod(description))
	fmt.Fprintf(b, "type %s string\n\nconst (\n", typeName)
	for _, v := range values {
		name := constPrefix + toCamel(strings.NewReplacer(".", "_", "-", "_").Replace(v))
		fmt.Fprintf(b, "\t// %s is the %q %s value.\n", name, v, typeName)
		fmt.Fprintf(b, "\t%s %s = %q\n", name, typeName, v)
	}
	fmt.Fprintf(b, ")\n\n")
}

// genStruct emits a Go struct for the given schema. extraFields are appended
// verbatim before the closing brace (e.g. unexported fields not present in the
// OpenAPI spec, like the back-reference to *Client on Leg/Room).
func genStruct(b *bytes.Buffer, schemaName string, s *Schema, extraFields ...string) {
	typeName := goTypeName(schemaName)
	reqSet := make(map[string]bool, len(s.Required))
	for _, r := range s.Required {
		reqSet[r] = true
	}

	// allOf composition: $ref parts become embedded structs, inline parts have
	// their properties merged in after the schema's own.
	type propRef struct {
		name string
		s    *Schema
	}
	props := make([]propRef, 0, len(s.Properties.keys))
	for _, p := range s.Properties.keys {
		props = append(props, propRef{p, s.Properties.vals[p]})
	}
	var embeds []string
	for _, part := range s.AllOf {
		if part.Ref != "" {
			embeds = append(embeds, goTypeName(deref(part.Ref)))
			continue
		}
		for _, p := range part.Properties.keys {
			props = append(props, propRef{p, part.Properties.vals[p]})
		}
		for _, r := range part.Required {
			reqSet[r] = true
		}
	}

	if s.Description != "" {
		fmt.Fprintf(b, "// %s %s\n", typeName, ensurePeriod(s.Description))
	} else {
		fmt.Fprintf(b, "// %s %s\n", typeName, descFromName(typeName))
	}
	fmt.Fprintf(b, "type %s struct {\n", typeName)

	for _, e := range embeds {
		fmt.Fprintf(b, "\t%s\n", e)
	}

	for _, p := range props {
		prop, pSchema := p.name, p.s

		// Field name.
		fieldName := toCamel(prop)
		if overrides, ok := fieldNameOverrides[schemaName]; ok {
			if n, ok := overrides[prop]; ok {
				fieldName = n
			}
		}

		// Field type — check explicit overrides first, then enum refs, then derive.
		var fieldType string
		if typeOvr, ok := fieldTypeOverrides[schemaName]; ok {
			fieldType = typeOvr[prop]
		}
		if fieldType == "" {
			if enumRefs, ok := enumTypeRefs[schemaName]; ok {
				fieldType = enumRefs[prop]
			}
		}
		if fieldType == "" {
			fieldType = goType(pSchema)
		}

		// JSON tag.
		tag := prop
		if !reqSet[prop] {
			tag += ",omitempty"
		}

		// Field comment from OpenAPI description.
		if pSchema.Description != "" {
			fmt.Fprintf(b, "\t// %s\n", ensurePeriod(pSchema.Description))
		}

		fmt.Fprintf(b, "\t%s %s `json:%q`\n", fieldName, fieldType, tag)
	}
	for _, ef := range extraFields {
		fmt.Fprintf(b, "\t%s\n", ef)
	}
	fmt.Fprintf(b, "}\n\n")
}

// ── File generators ───────────────────────────────────────────────────────────

// genModels emits models.go. placeholders holds the Go names of types the spec
// references but never defines (computed in main from specRefs); each gets a
// json.RawMessage alias so a dangling $ref degrades to "decode it yourself"
// instead of breaking the build.
func genModels(schemas map[string]*Schema, placeholders []string) []byte {
	var b bytes.Buffer

	// LegType — derived from Leg.properties.type.enum
	genEnum(&b, "LegType", "LegType", "identifies the type of a voice leg.",
		schemas["Leg"].Properties.vals["type"].Enum)

	// LegState — derived from Leg.properties.state.enum.
	// LegStatePending is kept for legs that have been created but not yet ringing.
	legStateVals := schemas["Leg"].Properties.vals["state"].Enum
	genEnum(&b, "LegState", "LegState", "is the current state of a leg.",
		append([]string{"pending"}, legStateVals...))

	// WebhookEventType — top-level string enum schema.
	genEnum(&b, "WebhookEventType", "Event", "is the type of a webhook event.",
		schemas["WebhookEventType"].Enum)

	// Type aliases for schemas referenced but not defined in the spec.
	for _, name := range placeholders {
		fmt.Fprintf(&b, "// %s is referenced in the spec but not fully defined; use json.RawMessage to decode.\n", name)
		fmt.Fprintf(&b, "type %s = json.RawMessage\n\n", name)
	}

	// Core resource structs. Leg and Room carry an unexported back-reference to
	// the *Client that produced them so receiver methods (l.Mute, r.Play, etc.)
	// can issue HTTP calls without the caller threading the client through.
	// The field is unexported and has no JSON tag, so encoding/json ignores it.
	for _, name := range []string{"Leg", "Room"} {
		s, ok := schemas[name]
		if !ok {
			log.Printf("warning: schema %q not found, skipping", name)
			continue
		}
		genStruct(&b, name, s, "client *Client")
	}

	return fmtGo(composeFile(generatedHeader, b.Bytes(), "encoding/json"))
}

// genRequests emits requests.go: every schema in components.schemas, in spec
// declaration order, except the ones another pass owns (schemasEmittedElsewhere).
// The policy is deliberately "emit everything, skip a known few" — a whitelist
// would silently omit schemas added to the spec, leaving the generated client
// referencing types that were never declared.
func genRequests(schemas map[string]*Schema, order []string) []byte {
	var b bytes.Buffer

	for _, name := range order {
		if schemasEmittedElsewhere[name] {
			continue
		}
		genStruct(&b, name, schemas[name])
	}

	// ICECandidateInit — hardcoded to include usernameFragment, a standard
	// WebRTC field that is part of RTCIceCandidateInit but absent from the spec.
	b.WriteString("// ICECandidateInit is a WebRTC ICE candidate initialisation struct.\n")
	b.WriteString("type ICECandidateInit struct {\n")
	b.WriteString("\tCandidate        string  `json:\"candidate\"`\n")
	b.WriteString("\tSDPMid           *string `json:\"sdpMid,omitempty\"`\n")
	b.WriteString("\tSDPMLineIndex    *uint16 `json:\"sdpMLineIndex,omitempty\"`\n")
	b.WriteString("\tUsernameFragment *string `json:\"usernameFragment,omitempty\"`\n")
	b.WriteString("}\n\n")

	return fmtGo(composeFile(generatedHeader, b.Bytes(), "encoding/json"))
}

func genResponses(schemas map[string]*Schema) []byte {
	var b bytes.Buffer

	responseSchemas := []string{
		"StatusResponse",
	}
	for _, name := range responseSchemas {
		s, ok := schemas[name]
		if !ok {
			log.Printf("warning: schema %q not found, skipping", name)
			continue
		}
		genStruct(&b, name, s)
	}

	return fmtGo(composeFile(generatedHeader, b.Bytes()))
}

// ── Event type generation from x-webhooks ────────────────────────────────────

// webhookEventInfo holds the parsed data for one x-webhook entry.
type webhookEventInfo struct {
	eventName string // e.g. "leg.ringing"
	summary   string
	props     orderedProps
	required  map[string]bool
}

// eventTypeName converts "leg.ringing" → "LegRingingEvent".
func eventTypeName(name string) string {
	return toCamel(strings.NewReplacer(".", "_", "-", "_").Replace(name)) + "Event"
}

// extractWebhooks parses the webhooks section into a slice of
// webhookEventInfo. A webhook whose payload it cannot read is an error: a
// skipped one would silently drop an event type from the SDK.
func extractWebhooks(wh orderedWebhooks, schemas map[string]*Schema) ([]webhookEventInfo, error) {
	var events []webhookEventInfo
	for _, name := range wh.keys {
		item := wh.vals[name]
		op := item.Post
		if op == nil || op.RequestBody == nil {
			return nil, fmt.Errorf("webhook %q: no POST requestBody", name)
		}
		media, ok := op.RequestBody.Content["application/json"]
		if !ok || media.Schema == nil {
			return nil, fmt.Errorf("webhook %q: no application/json schema", name)
		}

		info := webhookEventInfo{
			eventName: name,
			summary:   op.Summary,
			required:  make(map[string]bool),
		}
		if err := collectEventProps(&info, media.Schema, schemas, true); err != nil {
			return nil, fmt.Errorf("webhook %q: %w", name, err)
		}
		events = append(events, info)
	}
	return events, nil
}

// collectEventProps gathers an event payload's own properties. The payload is
// usually allOf [WebhookEvent ref, inline object]; the WebhookEvent envelope
// is the embedded Event struct, so a ref to it contributes nothing. Any other
// ref is followed into components.schemas, and inline parts are merged.
func collectEventProps(info *webhookEventInfo, s *Schema, schemas map[string]*Schema, top bool) error {
	if s.Ref != "" {
		name := deref(s.Ref)
		if name == "WebhookEvent" {
			return nil
		}
		target, ok := schemas[name]
		if !ok {
			return fmt.Errorf("payload references undefined schema %q", name)
		}
		return collectEventProps(info, target, schemas, false)
	}
	if top && len(s.AllOf) == 0 && len(s.Properties.keys) == 0 {
		return fmt.Errorf("payload is neither allOf, a $ref nor an object with properties")
	}
	for _, part := range s.AllOf {
		if err := collectEventProps(info, part, schemas, false); err != nil {
			return err
		}
	}
	for _, p := range s.Properties.keys {
		if _, dup := info.props.vals[p]; dup {
			continue
		}
		if info.props.vals == nil {
			info.props.vals = map[string]*Schema{}
		}
		info.props.keys = append(info.props.keys, p)
		info.props.vals[p] = s.Properties.vals[p]
	}
	for _, r := range s.Required {
		info.required[r] = true
	}
	return nil
}

// eventFieldName returns the Go field name for an event payload property.
// Every event struct embeds the base Event, so a property whose camelised name
// is "Event" (stt.turn carries a turn-boundary field literally named "event")
// would redeclare the embedded field. Qualify it with the last segment of the
// event name instead: stt.turn's "event" → TurnEvent. The JSON tag is
// unaffected, so the wire format does not change.
func eventFieldName(eventName, prop string) string {
	name := toCamel(prop)
	if name != "Event" {
		return name
	}
	segs := strings.Split(eventName, ".")
	return toCamel(segs[len(segs)-1]) + name
}

// eventFieldType is goType plus inline structs for object properties that
// declare their fields, as a pointer when the object may be null.
func eventFieldType(s *Schema) string {
	if s.Type != "object" || len(s.Properties.keys) == 0 {
		return goType(s)
	}
	if s.Nullable {
		return "*" + genNestedStruct(s)
	}
	return genNestedStruct(s)
}

// genNestedStruct generates an inline struct type string for an object property.
func genNestedStruct(s *Schema) string {
	var b strings.Builder
	b.WriteString("struct {\n")
	reqSet := make(map[string]bool, len(s.Required))
	for _, r := range s.Required {
		reqSet[r] = true
	}
	for _, prop := range s.Properties.keys {
		ps := s.Properties.vals[prop]
		fieldName := toCamel(prop)
		fieldType := eventFieldType(ps)
		tag := prop
		if !reqSet[prop] {
			tag += ",omitempty"
		}
		if ps.Description != "" {
			fmt.Fprintf(&b, "\t\t// %s\n", ensurePeriod(ps.Description))
		}
		fmt.Fprintf(&b, "\t\t%s %s `json:%q`\n", fieldName, fieldType, tag)
	}
	b.WriteString("\t}")
	return b.String()
}

func genEvents(webhooks orderedWebhooks, schemas map[string]*Schema) ([]byte, error) {
	events, err := extractWebhooks(webhooks, schemas)
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer

	// Base Event struct matching WebhookEvent schema.
	b.WriteString("// Event is the base envelope for all webhook/WebSocket events.\n")
	b.WriteString("type Event struct {\n")
	b.WriteString("\tType       WebhookEventType `json:\"type\"`\n")
	b.WriteString("\tTimestamp  time.Time         `json:\"timestamp\"`\n")
	b.WriteString("\tInstanceID string            `json:\"instance_id,omitempty\"`\n")
	b.WriteString("}\n\n")

	// Per-event structs.
	for _, ev := range events {
		typeName := eventTypeName(ev.eventName)
		if ev.summary != "" {
			fmt.Fprintf(&b, "// %s is fired when: %s\n", typeName, strings.ToLower(ev.summary[:1])+ev.summary[1:])
		}
		fmt.Fprintf(&b, "type %s struct {\n", typeName)
		b.WriteString("\tEvent\n")

		for _, prop := range ev.props.keys {
			ps := ev.props.vals[prop]
			fieldName := eventFieldName(ev.eventName, prop)
			fieldType := eventFieldType(ps)

			tag := prop
			if !ev.required[prop] {
				tag += ",omitempty"
			}
			if ps.Description != "" {
				fmt.Fprintf(&b, "\t// %s\n", ensurePeriod(ps.Description))
			}
			fmt.Fprintf(&b, "\t%s %s `json:%q`\n", fieldName, fieldType, tag)
		}

		b.WriteString("}\n\n")
	}

	// ParseEvent unmarshals raw JSON into the correct typed event struct.
	b.WriteString("// ParseEvent unmarshals raw JSON into the appropriate typed event struct.\n")
	b.WriteString("func ParseEvent(data []byte) (interface{}, error) {\n")
	b.WriteString("\tvar base Event\n")
	b.WriteString("\tif err := json.Unmarshal(data, &base); err != nil {\n")
	b.WriteString("\t\treturn nil, fmt.Errorf(\"parse event envelope: %w\", err)\n")
	b.WriteString("\t}\n")
	b.WriteString("\tswitch base.Type {\n")

	for _, ev := range events {
		typeName := eventTypeName(ev.eventName)
		constName := "Event" + toCamel(strings.NewReplacer(".", "_", "-", "_").Replace(ev.eventName))
		fmt.Fprintf(&b, "\tcase %s:\n", constName)
		fmt.Fprintf(&b, "\t\tvar e %s\n", typeName)
		b.WriteString("\t\tif err := json.Unmarshal(data, &e); err != nil {\n")
		b.WriteString("\t\t\treturn nil, err\n")
		b.WriteString("\t\t}\n")
		b.WriteString("\t\treturn &e, nil\n")
	}

	b.WriteString("\tdefault:\n")
	b.WriteString("\t\treturn &base, nil\n")
	b.WriteString("\t}\n")
	b.WriteString("}\n")

	return fmtGo(composeFile(generatedHeader, b.Bytes(), "encoding/json", "fmt", "time")), nil
}

// ── Client method generation from paths ──────────────────────────────────────

// opInfo holds everything needed to generate a Client method.
type opInfo struct {
	operationID string
	httpMethod  string // "GET", "POST", etc.
	path        string // URL path template e.g. "/legs/{id}/amd"
	summary     string
	tag         string   // first tag
	reqType     string   // Go request type (empty = no body)
	respType    string   // Go response type (without * or [])
	respSlice   bool     // true if response is []Type
	pathParams  []string // path params after applying receiver scope (e.g. ["playbackID"])
	// receiver = "Leg", "Room", or "" (= Client). When non-empty, the first
	// {id} in the path is consumed by the receiver's ID field and the method
	// is generated with the matching pointer receiver.
	receiver string
}

// resourceScope inspects a path and decides whether the operation belongs on
// a *Leg, *Room, or stays on *Client. It returns the receiver type ("Leg",
// "Room", or "") and the slice of path params remaining after the leading
// resource ID is consumed by the receiver. For "/legs/{id}/play/{playbackID}"
// it returns ("Leg", ["playbackID"]); for "/legs" it returns ("", nil).
func resourceScope(path string, params []string) (string, []string) {
	scopes := []struct {
		prefix string
		recv   string
	}{
		{"/legs/{id}", "Leg"},
		{"/rooms/{id}", "Room"},
	}
	for _, sc := range scopes {
		if path == sc.prefix || strings.HasPrefix(path, sc.prefix+"/") {
			rest := []string{}
			if len(params) > 0 {
				rest = append(rest, params[1:]...)
			}
			return sc.recv, rest
		}
	}
	return "", params
}

var pathParamRe = regexp.MustCompile(`\{(\w+)\}`)

// extractPathParams returns parameter names from a path template.
func extractPathParams(path string) []string {
	matches := pathParamRe.FindAllStringSubmatch(path, -1)
	var params []string
	for _, m := range matches {
		params = append(params, m[1])
	}
	return params
}

// buildGoPath converts a path template into a Go expression that concatenates
// literals with parameter expressions. Path params are referenced by their
// name unless overridden via subs (e.g. {"id": "l.ID"} for receiver methods).
//
//	"/legs/{id}/play/{playbackID}", nil          → "/legs/"+id+"/play/"+playbackID
//	"/legs/{id}/mute", {"id": "l.ID"}            → "/legs/"+l.ID+"/mute"
func buildGoPath(path string, subs map[string]string) string {
	parts := pathParamRe.Split(path, -1)
	params := pathParamRe.FindAllStringSubmatch(path, -1)
	var b strings.Builder
	for i, lit := range parts {
		if i > 0 {
			name := params[i-1][1]
			expr := name
			if sub, ok := subs[name]; ok {
				expr = sub
			}
			b.WriteString("+" + expr)
			if lit != "" {
				b.WriteString("+")
			}
		}
		if lit != "" {
			b.WriteString(fmt.Sprintf("%q", lit))
		}
	}
	return b.String()
}

// httpMethodConst maps lowercase HTTP verbs to net/http constants.
var httpMethodConst = map[string]string{
	"GET":    "http.MethodGet",
	"POST":   "http.MethodPost",
	"PUT":    "http.MethodPut",
	"PATCH":  "http.MethodPatch",
	"DELETE": "http.MethodDelete",
}

// methodNameOverrides: operationId → Go method name (when toCamel is wrong
// or when the Leg/Room suffix should be dropped for receiver methods).
//
// Methods scoped to /legs/{id}/... and /rooms/{id}/... are emitted on *Leg
// and *Room respectively, so the trailing "Leg"/"Room" in the operationId is
// redundant — strip it here. Operations on *Client (no ID in path) keep
// their full names (e.g. createLeg → CreateLeg, listRooms → ListRooms).
var methodNameOverrides = map[string]string{
	// Leg-scoped: drop "Leg" suffix.
	"deleteLeg":     "Hangup",
	"answerLeg":     "Answer",
	"earlyMediaLeg": "EarlyMedia",
	"ringLeg":       "Ring",
	"muteLeg":       "Mute",
	"unmuteLeg":     "Unmute",
	"holdLeg":       "Hold",
	"unholdLeg":     "Unhold",
	"transferLeg":   "Transfer",
	// "Accept" / "Reject" would collide with the Leg.AcceptDTMF data field; use
	// the toggle verbs instead.
	"acceptDTMFLeg":      "EnableDTMF",
	"rejectDTMFLeg":      "DisableDTMF",
	"playLeg":            "Play",
	"volumePlayLeg":      "VolumePlay",
	"stopPlayLeg":        "StopPlay",
	"ttsLeg":             "PlayTTS",
	"recordLeg":          "Record",
	"stopRecordLeg":      "StopRecord",
	"pauseRecordLeg":     "PauseRecord",
	"resumeRecordLeg":    "ResumeRecord",
	"sttLeg":             "STT",
	"stopSTTLeg":         "StopSTT",
	"stopAgentLeg":       "StopAgent",
	"startAMDLeg":        "StartAMD",
	"agentLegElevenLabs": "ElevenLabsAgent",
	"agentLegVAPI":       "VAPIAgent",
	"agentLegPipecat":    "PipecatAgent",
	"agentLegDeepgram":   "DeepgramAgent",
	"agentLegMessage":    "AgentMessage",
	"setLegRole":         "SetRole",

	// Room-scoped: drop "Room" suffix.
	"deleteRoom":          "Delete",
	"getRoomRouting":      "GetRouting",
	"setRoomRouting":      "SetRouting",
	"updateRoomRouting":   "UpdateRouting",
	"addLegToRoom":        "AddLeg",
	"removeLegFromRoom":   "RemoveLeg",
	"playRoom":            "Play",
	"volumePlayRoom":      "VolumePlay",
	"stopPlayRoom":        "StopPlay",
	"ttsRoom":             "PlayTTS",
	"recordRoom":          "Record",
	"stopRecordRoom":      "StopRecord",
	"pauseRecordRoom":     "PauseRecord",
	"resumeRecordRoom":    "ResumeRecord",
	"sttRoom":             "STT",
	"stopSTTRoom":         "StopSTT",
	"stopAgentRoom":       "StopAgent",
	"agentRoomElevenLabs": "ElevenLabsAgent",
	"agentRoomVAPI":       "VAPIAgent",
	"agentRoomPipecat":    "PipecatAgent",
	"agentRoomDeepgram":   "DeepgramAgent",
	"agentRoomMessage":    "AgentMessage",

	// SIP trunks / registrations: operationIds embed the "SIP" acronym in a
	// way toCamel cannot split, and the registration-attempt names are
	// shortened to match their VSI counterparts in vsi.go.
	"createSIPTrunk":                  "CreateSIPTrunk",
	"listSIPTrunks":                   "ListSIPTrunks",
	"getSIPTrunk":                     "GetSIPTrunk",
	"deleteSIPTrunk":                  "DeleteSIPTrunk",
	"listSIPRegistrations":            "ListSIPRegistrations",
	"deleteSIPRegistration":           "DeleteSIPRegistration",
	"challengeSIPRegistrationAttempt": "ChallengeRegistration",
	"acceptSIPRegistrationAttempt":    "AcceptRegistration",
	"rejectSIPRegistrationAttempt":    "RejectRegistration",

	// Other Leg-scoped operationIds that don't carry the suffix
	// (sendDTMF, getICECandidates, addICECandidate) keep their toCamel default
	// and become methods on *Leg automatically: SendDTMF, GetICECandidates,
	// AddICECandidate.
}

// forceClientReceiver: operationIds whose path matches a resource scope but
// which should still be emitted as a Client method (not on *Leg / *Room).
// getLeg and getRoom are the canonical "fetch resource by ID" calls, so they
// stay on *Client where callers naturally invoke them with just the ID.
// pathEscapeParams: operationId → path params that must be percent-encoded
// before being spliced into the URL. An AOR is a full SIP URI, so its ":" and
// "@" have to be escaped for the server to match the binding.
var pathEscapeParams = map[string][]string{
	"deleteSIPRegistration": {"aor"},
}

var forceClientReceiver = map[string]bool{
	"getLeg":  true,
	"getRoom": true,
}

// responseTypeOverrides: operationId → Go response type.
// Used when the spec says StatusResponse but the server returns a richer type
// defined in hand-maintained responses_extra.go.
var responseTypeOverrides = map[string]string{
	"playLeg":          "PlaybackResponse",
	"ttsLeg":           "TTSResponse",
	"recordLeg":        "RecordingResponse",
	"stopRecordLeg":    "RecordingResponse",
	"playRoom":         "PlaybackResponse",
	"ttsRoom":          "TTSResponse",
	"recordRoom":       "RecordingResponse",
	"stopRecordRoom":   "RecordingResponse",
	"addLegToRoom":     "AddLegResponse",
	"webrtcOffer":      "WebRTCOfferResponse",
	"getICECandidates": "ICECandidatesResponse",
}

// requestTypeOverrides: operationId → Go request type.
// Used when the spec doesn't include a requestBody but the client sends one.
var requestTypeOverrides = map[string]string{
	"addICECandidate": "ICECandidateInit",
}

// skipOperations are not generated (websocket, observability, etc.).
var skipOperations = map[string]bool{
	"wsRoom":         true,
	"vsi":            true,
	"getMetrics":     true,
	"pprofIndex":     true,
	"pprofCPU":       true,
	"pprofHeap":      true,
	"pprofGoroutine": true,
}

// tagFile maps an OpenAPI tag to the output Go filename.
var tagFile = map[string]string{
	"Instance":          "instance.go",
	"Legs":              "legs.go",
	"Rooms":             "rooms.go",
	"WebRTC":            "webrtc.go",
	"SIP Trunks":        "trunks.go",
	"SIP Registrations": "registrations.go",
}

// ignoredTags are spec tags whose operations deliberately have no generated
// client method. Every other tag must be routed by tagFile: an unknown tag is
// an error, so a new API area cannot silently miss the SDK.
var ignoredTags = map[string]string{
	"Observability": "metrics, health and pprof are for operators, not SDK callers",
}

// extractOps walks the parsed paths and returns operations grouped by tag.
// Every operation must end up generated, skipped by name or tag, or be an
// error — never dropped silently.
func extractOps(paths orderedPaths) ([]opInfo, error) {
	var ops []opInfo

	for _, path := range paths.keys {
		item := paths.vals[path]

		type methodOp struct {
			verb string
			op   *Operation
		}
		// Iterate methods in a stable order.
		for _, mo := range []methodOp{
			{"GET", item.Get},
			{"POST", item.Post},
			{"PUT", item.Put},
			{"PATCH", item.Patch},
			{"DELETE", item.Delete},
		} {
			if mo.op == nil {
				continue
			}
			op := mo.op
			if skipOperations[op.OperationID] {
				continue
			}
			where := fmt.Sprintf("%s %s (%s)", mo.verb, path, op.OperationID)
			if op.OperationID == "" {
				return nil, fmt.Errorf("%s: no operationId", where)
			}
			if len(op.Tags) == 0 {
				return nil, fmt.Errorf("%s: no tags; add one routed by tagFile or list it in skipOperations", where)
			}
			tag := op.Tags[0]
			if _, ignored := ignoredTags[tag]; ignored {
				continue
			}
			if _, ok := tagFile[tag]; !ok {
				return nil, fmt.Errorf("%s: tag %q is neither in tagFile nor in ignoredTags", where, tag)
			}

			allParams := extractPathParams(path)
			recv, restParams := resourceScope(path, allParams)
			if forceClientReceiver[op.OperationID] {
				recv = ""
				restParams = allParams
			}
			info := opInfo{
				operationID: op.OperationID,
				httpMethod:  mo.verb,
				path:        path,
				summary:     op.Summary,
				tag:         tag,
				pathParams:  restParams,
				receiver:    recv,
			}

			// Request body type.
			if override, ok := requestTypeOverrides[op.OperationID]; ok {
				info.reqType = override
			} else if op.RequestBody != nil {
				media, ok := op.RequestBody.Content["application/json"]
				if !ok || media.Schema == nil || media.Schema.Ref == "" {
					return nil, fmt.Errorf("%s: request body is not a $ref to a component schema; add a requestTypeOverrides entry", where)
				}
				info.reqType = goTypeName(deref(media.Schema.Ref))
			}

			// Response type.
			if override, ok := responseTypeOverrides[op.OperationID]; ok {
				info.respType = override
			} else {
				// Check 200, then 201/202 (async accepts that still
				// carry a body, e.g. createSIPTrunk).
				for _, code := range []string{"200", "201", "202"} {
					resp, ok := op.Responses[code]
					if !ok || resp.Content == nil {
						continue
					}
					media, ok := resp.Content["application/json"]
					if !ok || media.Schema == nil {
						continue
					}
					s := media.Schema
					if s.Type == "array" && s.Items != nil && s.Items.Ref != "" {
						info.respType = goTypeName(deref(s.Items.Ref))
						info.respSlice = true
					} else if s.Ref != "" {
						info.respType = goTypeName(deref(s.Ref))
					} else {
						return nil, fmt.Errorf("%s: %s response is not a $ref (or array of $ref) to a component schema; add a responseTypeOverrides entry", where, code)
					}
					break
				}
				if info.respType == "" {
					info.respType = "StatusResponse"
				}
			}

			ops = append(ops, info)
		}
	}
	return ops, nil
}

// goMethodName returns the Go method name for an operation.
func goMethodName(opID string) string {
	if name, ok := methodNameOverrides[opID]; ok {
		return name
	}
	return toCamel(opID)
}

// genClientFile generates a Go source file with methods for ops. Each op
// becomes either a method on *Leg, *Room, or *Client depending on its path
// scope (see resourceScope). Methods returning *Leg / *Room / []Leg / []Room
// also populate the unexported client back-reference on the result so the
// returned object can be used to make further API calls.
func genClientFile(ops []opInfo) []byte {
	var b bytes.Buffer

	for _, op := range ops {
		methodName := goMethodName(op.operationID)

		// Receiver-specific shorthand: which Go expression replaces {id} in the
		// path, what the receiver/client expression is, and the function header.
		var (
			recvVar    string
			clientExpr string
			pathSubs   map[string]string
			receiver   string
		)
		switch op.receiver {
		case "Leg":
			recvVar = "l"
			clientExpr = "l.client"
			pathSubs = map[string]string{"id": "l.ID"}
			receiver = "(l *Leg)"
		case "Room":
			recvVar = "r"
			clientExpr = "r.client"
			pathSubs = map[string]string{"id": "r.ID"}
			receiver = "(r *Room)"
		default:
			recvVar = "c"
			clientExpr = "c"
			pathSubs = nil
			receiver = "(c *Client)"
		}
		_ = recvVar

		for _, p := range pathEscapeParams[op.operationID] {
			if pathSubs == nil {
				pathSubs = map[string]string{}
			}
			pathSubs[p] = "url.PathEscape(" + p + ")"
		}

		// Build godoc comment.
		if op.summary != "" {
			fmt.Fprintf(&b, "// %s %s\n", methodName, strings.ToLower(op.summary[:1])+op.summary[1:])
		}

		// Build function signature.
		var sigParams []string
		sigParams = append(sigParams, "ctx context.Context")
		for _, p := range op.pathParams {
			sigParams = append(sigParams, p+" string")
		}
		if op.reqType != "" {
			sigParams = append(sigParams, "req "+op.reqType)
		}

		var retType string
		if op.respSlice {
			retType = "[]" + op.respType
		} else {
			retType = "*" + op.respType
		}

		fmt.Fprintf(&b, "func %s %s(%s) (%s, error) {\n",
			receiver, methodName, strings.Join(sigParams, ", "), retType)

		// Body encoding.
		if op.reqType != "" {
			b.WriteString("\tbody, err := encodeJSON(req)\n")
			b.WriteString("\tif err != nil {\n")
			b.WriteString("\t\treturn nil, err\n")
			b.WriteString("\t}\n")
		}

		// Variable declaration.
		if op.respSlice {
			fmt.Fprintf(&b, "\tvar out []%s\n", op.respType)
		} else {
			fmt.Fprintf(&b, "\tvar out %s\n", op.respType)
		}

		// Body args + return.
		goPath := buildGoPath(op.path, pathSubs)
		bodyArg := "nil"
		if op.reqType != "" {
			bodyArg = "body"
		}
		mc := httpMethodConst[op.httpMethod]
		needsClientBackref := op.respType == "Leg" || op.respType == "Room"

		if needsClientBackref {
			// Two-line form so we can populate out.client / out[i].client between
			// the HTTP call and the return.
			fmt.Fprintf(&b, "\tif err := %s.do(ctx, %s, %s, %s, &out); err != nil {\n",
				clientExpr, mc, goPath, bodyArg)
			if op.respSlice {
				b.WriteString("\t\treturn nil, err\n")
			} else {
				b.WriteString("\t\treturn nil, err\n")
			}
			b.WriteString("\t}\n")
			if op.respSlice {
				// Use the client value used for the call (clientExpr is "c", "l.client",
				// or "r.client" — all valid expressions for a *Client).
				fmt.Fprintf(&b, "\tfor i := range out {\n\t\tout[i].client = %s\n\t}\n", clientExpr)
				b.WriteString("\treturn out, nil\n")
			} else {
				fmt.Fprintf(&b, "\tout.client = %s\n", clientExpr)
				b.WriteString("\treturn &out, nil\n")
			}
		} else if op.respSlice {
			fmt.Fprintf(&b, "\treturn out, %s.do(ctx, %s, %s, %s, &out)\n", clientExpr, mc, goPath, bodyArg)
		} else {
			fmt.Fprintf(&b, "\treturn &out, %s.do(ctx, %s, %s, %s, &out)\n", clientExpr, mc, goPath, bodyArg)
		}

		b.WriteString("}\n\n")
	}

	return fmtGo(composeFile(generatedHeader, b.Bytes(), "context", "net/http", "net/url"))
}

// ── AsyncAPI / VSI generation ─────────────────────────────────────────────────
//
// genVSI emits a generated file with:
//   - Go structs for every payload/result schema in asyncapi components.schemas.
//   - One method per `recv_*` operation, attached to *EventStream, that calls
//     the hand-written EventStream.call() helper to perform the round-trip.
//
// Cross-file refs (e.g. openapi.yaml#/components/schemas/LegView) are resolved
// against the openapi schemas we already parsed; if the referenced type does
// not exist there, the field/return falls back to json.RawMessage so output
// still compiles.

const vsiFileHeader = "// Code generated by cmd/generate from asyncapi.yaml. DO NOT EDIT.\n\n"

// schemaGoType renders a JSON Schema as a Go type, handling refs (same-file
// or cross-file), arrays, and primitive scalars.
func schemaGoType(s *Schema, asyncSchemas, openSchemas map[string]*Schema) string {
	if s == nil {
		return "json.RawMessage"
	}
	if s.Ref != "" {
		return resolveRefType(s.Ref, asyncSchemas, openSchemas)
	}
	switch s.Type {
	case "array":
		if s.Items != nil {
			return "[]" + schemaGoType(s.Items, asyncSchemas, openSchemas)
		}
		return "[]json.RawMessage"
	case "string":
		return "string"
	case "integer":
		return "int"
	case "boolean":
		return "bool"
	case "number":
		return "float64"
	case "object":
		return "map[string]interface{}"
	}
	return "json.RawMessage"
}

// resolveRefType resolves a $ref to a Go type name. Cross-file refs whose
// target schema isn't present in openSchemas degrade to json.RawMessage so
// generation isn't blocked by a missing dependency.
func resolveRefType(ref string, asyncSchemas, openSchemas map[string]*Schema) string {
	hash := strings.Index(ref, "#")
	if hash < 0 {
		return "json.RawMessage"
	}
	tail := ref[hash+1:]
	if strings.HasPrefix(tail, "/") {
		tail = tail[1:]
	}
	parts := strings.Split(tail, "/")
	name := parts[len(parts)-1]
	if name == "" {
		return "json.RawMessage"
	}
	crossFile := hash > 0
	if crossFile {
		// AsyncAPI refers to OpenAPI types by their final Go name, which may
		// differ from the spec name (RoomCreateRequest → CreateRoomRequest).
		// Accept either form.
		if _, ok := openSchemas[name]; ok {
			return goTypeName(name)
		}
		for orig, renamed := range typeRenames {
			if renamed == name {
				if _, ok := openSchemas[orig]; ok {
					return renamed
				}
			}
		}
		// Falling back to json.RawMessage keeps generation working, but it
		// means a VSI command lost its typed payload or result — usually
		// because asyncapi.yaml refs a schema name openapi.yaml doesn't
		// publish. Say so rather than degrading silently.
		log.Printf("warning: %s does not resolve to a schema in openapi.yaml; falling back to json.RawMessage", ref)
		return "json.RawMessage"
	}
	if _, ok := asyncSchemas[name]; ok {
		return goTypeName(name)
	}
	if _, ok := openSchemas[name]; ok {
		return goTypeName(name)
	}
	return goTypeName(name)
}

// frameField returns the Go type for a wire-frame field (`payload` for
// command requests, `data` for `<cmd>.result` responses), and whether it
// exists. Missing means the command takes no input or returns no body. A
// schema with `type: "null"` is also treated as absent — that's how the
// AsyncAPI generator marks "this command has no payload".
func frameField(msg *aaMessage, fieldName string, asyncSchemas, openSchemas map[string]*Schema) (string, bool) {
	if msg == nil || msg.Payload == nil {
		return "", false
	}
	s := msg.Payload.Properties.vals[fieldName]
	if s == nil || s.Type == "null" {
		return "", false
	}
	return schemaGoType(s, asyncSchemas, openSchemas), true
}

// resolveOpMessage takes a $ref from an operation (request or reply) and
// returns the corresponding *aaMessage. Op message refs point at the channel
// (e.g. #/channels/vsi/messages/list_legs.result) where each entry is itself
// a $ref into components.messages. Returns nil if either hop fails.
func resolveOpMessage(spec *asyncAPISpec, ref string) *aaMessage {
	tail, ok := refTail(ref)
	if !ok || spec == nil {
		return nil
	}
	// Try direct lookup in components.messages first (for refs that already
	// point there directly).
	if m, ok := spec.Components.Messages[tail]; ok {
		return m
	}
	// Otherwise, search every channel for a matching message entry and
	// follow its $ref into components.messages.
	for _, ch := range spec.Channels {
		entry, ok := ch.Messages[tail]
		if !ok || entry == nil {
			continue
		}
		inner, ok := refTail(entry.Ref)
		if !ok {
			continue
		}
		if m, ok := spec.Components.Messages[inner]; ok {
			return m
		}
	}
	return nil
}

// genVSI emits the vsi.go file given a parsed AsyncAPI spec, the openapi
// schemas (for cross-file ref resolution), and the set of Go type names
// already declared from openapi.yaml (so a schema present in both specs is
// emitted once, from openapi).
func genVSI(spec *asyncAPISpec, openSchemas map[string]*Schema, openEmitted map[string]bool) []byte {
	var b bytes.Buffer

	asyncSchemas := spec.Components.Schemas

	// A schema declared in both specs is emitted once, from openapi (in
	// requests.go / models.go / the hardcoded ICECandidateInit block), and
	// skipped here so vsi.go references the existing type instead of
	// redeclaring it. Comparison is on the final Go type name, since asyncapi
	// names are lowerCamelCase and some openapi names are renamed.
	vsiSkip := func(name string) bool {
		return openEmitted[goTypeName(name)] || handWrittenTypes[goTypeName(name)]
	}

	// 1. Emit Go structs for every payload / result schema in deterministic
	//    order. Sort by Go type name for stable output.
	type namedSchema struct {
		raw string
		s   *Schema
	}
	var namedSchemas []namedSchema
	for k, s := range asyncSchemas {
		namedSchemas = append(namedSchemas, namedSchema{k, s})
	}
	sort.Slice(namedSchemas, func(i, j int) bool {
		return goTypeName(namedSchemas[i].raw) < goTypeName(namedSchemas[j].raw)
	})
	b.WriteString("// ── VSI payload / result schemas ──────────────────────────────────────────\n\n")
	for _, ns := range namedSchemas {
		if vsiSkip(ns.raw) {
			continue
		}
		genStruct(&b, ns.raw, ns.s)
	}

	// 2. Emit one method per recv_* operation, in document order.
	b.WriteString("// ── VSI command methods on *EventStream ───────────────────────────────────\n\n")
	for _, opName := range spec.Operations.keys {
		op := spec.Operations.vals[opName]
		if op.Action != "receive" || !strings.HasPrefix(opName, "recv_") {
			continue
		}
		cmdType := strings.TrimPrefix(opName, "recv_")
		methodName := toCamel(cmdType)

		// Resolve the request message → its payload field type (if any).
		var reqMsg *aaMessage
		if len(op.Messages) > 0 {
			reqMsg = resolveOpMessage(spec, op.Messages[0].Ref)
		}
		payloadType, hasPayload := frameField(reqMsg, "payload", asyncSchemas, openSchemas)

		// Resolve the result message → its data field type (if any). A reply
		// has both `<cmd>.result` and `error`; we want the former.
		var resMsg *aaMessage
		if op.Reply != nil {
			for _, mr := range op.Reply.Messages {
				name, ok := refTail(mr.Ref)
				if !ok || name == "error" {
					continue
				}
				resMsg = resolveOpMessage(spec, mr.Ref)
				if resMsg != nil {
					break
				}
			}
		}
		dataType, hasData := frameField(resMsg, "data", asyncSchemas, openSchemas)

		// Build the godoc.
		summary := op.Summary
		if summary == "" && reqMsg != nil {
			summary = reqMsg.Title
		}
		if summary != "" {
			fmt.Fprintf(&b, "// %s %s\n", methodName, strings.ToLower(summary[:1])+summary[1:])
		}

		// Signature.
		params := []string{"ctx context.Context"}
		if hasPayload {
			params = append(params, "payload "+payloadType)
		}
		retType := "error"
		if hasData {
			retType = "(" + dataType + ", error)"
		}
		fmt.Fprintf(&b, "func (s *EventStream) %s(%s) %s {\n",
			methodName, strings.Join(params, ", "), retType)

		// Body.
		payloadArg := "nil"
		if hasPayload {
			payloadArg = "payload"
		}
		if hasData {
			fmt.Fprintf(&b, "\tvar out %s\n", dataType)
			fmt.Fprintf(&b, "\treturn out, s.call(ctx, %q, %s, &out)\n", cmdType, payloadArg)
		} else {
			fmt.Fprintf(&b, "\treturn s.call(ctx, %q, %s, nil)\n", cmdType, payloadArg)
		}
		b.WriteString("}\n\n")
	}

	return fmtGo(composeFile(vsiFileHeader, b.Bytes(), "context", "encoding/json"))
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func fmtGo(src []byte) []byte {
	out, err := format.Source(src)
	if err != nil {
		// write re-runs gofmt and fails on this source with the error.
		return src
	}
	return out
}

func write(path string, data []byte) error {
	if _, err := format.Source(data); err != nil {
		return fmt.Errorf("%s: generated code does not parse: %w\n--- source ---\n%s", filepath.Base(path), err, data)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	log.Printf("wrote %s", path)
	return nil
}

// ── Drift checks ──────────────────────────────────────────────────────────────
//
// The override tables above are keyed by operationId, schema and property
// names. When the spec renames or removes one, its entry stops matching and
// the generated API changes shape without any error (a method silently loses
// its name override, a field its pointer type). overrideProblems turns every
// such orphan into an error.

func overrideProblems(spec *openAPISpec) []string {
	ops := map[string]string{} // operationId → path
	tagUsed := map[string]bool{}
	for _, path := range spec.Paths.keys {
		item := spec.Paths.vals[path]
		for _, op := range []*Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
			if op == nil {
				continue
			}
			ops[op.OperationID] = path
			if len(op.Tags) > 0 && !skipOperations[op.OperationID] {
				tagUsed[op.Tags[0]] = true
			}
		}
	}
	schemas := spec.Components.Schemas.vals

	var problems []string
	opTables := []struct {
		name string
		keys []string
	}{
		{"methodNameOverrides", mapKeys(methodNameOverrides)},
		{"responseTypeOverrides", mapKeys(responseTypeOverrides)},
		{"requestTypeOverrides", mapKeys(requestTypeOverrides)},
		{"skipOperations", mapKeys(skipOperations)},
		{"forceClientReceiver", mapKeys(forceClientReceiver)},
		{"pathEscapeParams", mapKeys(pathEscapeParams)},
	}
	for _, t := range opTables {
		for _, id := range t.keys {
			if _, ok := ops[id]; !ok {
				problems = append(problems, fmt.Sprintf("%s[%q]: no operation with that operationId", t.name, id))
			}
		}
	}
	for id, params := range pathEscapeParams {
		path, ok := ops[id]
		if !ok {
			continue
		}
		for _, p := range params {
			if !strings.Contains(path, "{"+p+"}") {
				problems = append(problems, fmt.Sprintf("pathEscapeParams[%q]: %s has no {%s}", id, path, p))
			}
		}
	}

	propTables := []struct {
		name  string
		props map[string][]string
	}{
		{"fieldNameOverrides", nestedKeys(fieldNameOverrides)},
		{"fieldTypeOverrides", nestedKeys(fieldTypeOverrides)},
		{"enumTypeRefs", nestedKeys(enumTypeRefs)},
	}
	for _, t := range propTables {
		for schema, props := range t.props {
			sc, ok := schemas[schema]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s[%q]: no such schema", t.name, schema))
				continue
			}
			for _, p := range props {
				if !schemaHasProp(sc, p, schemas) {
					// ICECandidateInit.usernameFragment is added on purpose.
					if t.name == "fieldTypeOverrides" && schema == "ICECandidateInit" {
						continue
					}
					problems = append(problems, fmt.Sprintf("%s[%q][%q]: schema has no such property", t.name, schema, p))
				}
			}
		}
	}
	for _, t := range []struct {
		name string
		keys []string
	}{
		{"typeRenames", mapKeys(typeRenames)},
		{"schemasEmittedElsewhere", mapKeys(schemasEmittedElsewhere)},
	} {
		for _, name := range t.keys {
			if _, ok := schemas[name]; !ok {
				problems = append(problems, fmt.Sprintf("%s[%q]: no such schema", t.name, name))
			}
		}
	}

	for _, t := range []struct {
		name string
		keys []string
	}{
		{"tagFile", mapKeys(tagFile)},
		{"ignoredTags", mapKeys(ignoredTags)},
	} {
		for _, tag := range t.keys {
			if !tagUsed[tag] {
				problems = append(problems, fmt.Sprintf("%s[%q]: no operation carries that tag", t.name, tag))
			}
		}
	}
	problems = append(problems, requiredSchemaProblems(spec)...)
	sort.Strings(problems)
	return problems
}

// requiredSchemaProblems checks the schemas genModels and genEvents read
// directly, so a spec change surfaces as an error instead of a nil deref or a
// ParseEvent case that does not compile.
func requiredSchemaProblems(spec *openAPISpec) []string {
	schemas := spec.Components.Schemas.vals
	var problems []string
	if leg, ok := schemas["Leg"]; ok {
		for _, p := range []string{"type", "state"} {
			if ps, ok := leg.Properties.vals[p]; !ok || len(ps.Enum) == 0 {
				problems = append(problems, fmt.Sprintf("schema Leg: property %q must carry an enum (LegType/LegState are built from it)", p))
			}
		}
	}
	evType, ok := schemas["WebhookEventType"]
	if !ok || len(evType.Enum) == 0 {
		return append(problems, "schema WebhookEventType must carry an enum of event names")
	}
	known := map[string]bool{}
	for _, e := range evType.Enum {
		known[e] = true
	}
	for _, wh := range []orderedWebhooks{spec.Webhooks, spec.XWebhooks} {
		for _, name := range wh.keys {
			if !known[name] {
				problems = append(problems, fmt.Sprintf("webhook %q is missing from the WebhookEventType enum", name))
			}
		}
	}
	return problems
}

func schemaHasProp(s *Schema, prop string, schemas map[string]*Schema) bool {
	if _, ok := s.Properties.vals[prop]; ok {
		return true
	}
	for _, part := range s.AllOf {
		if part.Ref != "" {
			if t, ok := schemas[deref(part.Ref)]; ok && schemaHasProp(t, prop, schemas) {
				return true
			}
			continue
		}
		if schemaHasProp(part, prop, schemas) {
			return true
		}
	}
	return false
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func nestedKeys[V any](m map[string]map[string]V) map[string][]string {
	out := make(map[string][]string, len(m))
	for k, inner := range m {
		out[k] = mapKeys(inner)
	}
	return out
}

// unsupportedSchemas lists every schema that fell back to an untyped Go value
// because it has no single type (see Schema.Unsupported).
func unsupportedSchemas(spec *openAPISpec) []string {
	var out []string
	var walk func(where string, s *Schema)
	walk = func(where string, s *Schema) {
		if s == nil {
			return
		}
		if s.Unsupported != "" {
			out = append(out, where+": "+s.Unsupported)
		}
		for _, p := range s.Properties.keys {
			walk(where+"."+p, s.Properties.vals[p])
		}
		walk(where+"[]", s.Items)
		walk(where+"{}", s.AdditionalProperties)
		for i, part := range s.AllOf {
			walk(fmt.Sprintf("%s.allOf[%d]", where, i), part)
		}
	}
	for _, name := range spec.Components.Schemas.keys {
		if schemasEmittedElsewhere[name] {
			continue
		}
		walk(name, spec.Components.Schemas.vals[name])
	}
	for _, wh := range []orderedWebhooks{spec.Webhooks, spec.XWebhooks} {
		for _, name := range wh.keys {
			if op := wh.vals[name].Post; op != nil && op.RequestBody != nil {
				if m := op.RequestBody.Content["application/json"]; m != nil {
					walk("webhook "+name, m.Schema)
				}
			}
		}
	}
	return out
}

// ── Entry point ───────────────────────────────────────────────────────────────

func main() {
	openapi := flag.String("openapi", "", "path to openapi.yaml (required)")
	asyncapi := flag.String("asyncapi", "", "path to asyncapi.yaml (optional; enables vsi.go generation)")
	out := flag.String("out", ".", "output directory for generated .go files")
	flag.Parse()

	if *openapi == "" {
		flag.Usage()
		os.Exit(1)
	}
	if err := run(*openapi, *asyncapi, *out); err != nil {
		log.Fatal(err)
	}
}

// run generates every file into out. It writes nothing unless the whole
// spec was understood.
func run(openapiPath, asyncapiPath, out string) error {
	raw, err := os.ReadFile(openapiPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", openapiPath, err)
	}

	var spec openAPISpec
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("parse openapi.yaml: %w", err)
	}
	if err := checkVersion("openapi", spec.OpenAPI, "3", "0", "1"); err != nil {
		return err
	}
	if problems := overrideProblems(&spec); len(problems) > 0 {
		return fmt.Errorf("cmd/generate tables are out of step with openapi.yaml:\n  %s", strings.Join(problems, "\n  "))
	}
	for _, u := range unsupportedSchemas(&spec) {
		log.Printf("warning: %s has no single Go type; generated as an untyped value", u)
	}
	webhooks, err := spec.events()
	if err != nil {
		return err
	}

	schemas := spec.Components.Schemas.vals
	schemaOrder := spec.Components.Schemas.keys

	// Parse asyncapi.yaml up front (if provided) so its schema names are known
	// before generating the type files: genVSI emits a real struct for those,
	// so they need neither a placeholder alias nor a second declaration.
	var aaSpec *asyncAPISpec
	asyncDefined := map[string]bool{}
	if asyncapiPath != "" {
		raw, err := os.ReadFile(asyncapiPath)
		if err != nil {
			return fmt.Errorf("read %s: %w", asyncapiPath, err)
		}
		var s asyncAPISpec
		if err := yaml.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("parse asyncapi.yaml: %w", err)
		}
		if err := checkVersion("asyncapi", s.AsyncAPI, "3", "0", "1"); err != nil {
			return err
		}
		aaSpec = &s
		for name := range aaSpec.Components.Schemas {
			asyncDefined[goTypeName(name)] = true
		}
	}

	// Every Go type name declared from openapi.yaml: the schemas genRequests
	// emits plus the ones other passes own. genVSI skips these, and a $ref to
	// one of them needs no placeholder.
	openEmitted := map[string]bool{}
	for _, name := range schemaOrder {
		openEmitted[goTypeName(name)] = true
	}

	// Schema names the spec references but never defines (a dangling $ref, e.g.
	// a webhook payload pointing at a type nobody wrote). Without a declaration
	// the generated code would not compile, so alias each to json.RawMessage.
	var placeholders []string
	for name := range specRefs(&spec) {
		goName := goTypeName(name)
		if openEmitted[goName] || asyncDefined[goName] || handWrittenTypes[goName] {
			continue
		}
		placeholders = append(placeholders, goName)
	}
	sort.Strings(placeholders)
	for _, name := range placeholders {
		log.Printf("warning: %s is referenced but not defined in the spec; emitting a json.RawMessage alias", name)
	}

	evData, err := genEvents(webhooks, schemas)
	if err != nil {
		return err
	}
	allOps, err := extractOps(spec.Paths)
	if err != nil {
		return err
	}

	files := map[string][]byte{
		"models.go":    genModels(schemas, placeholders),
		"requests.go":  genRequests(schemas, schemaOrder),
		"responses.go": genResponses(schemas),
		"events.go":    evData,
	}
	grouped := make(map[string][]opInfo)
	for _, op := range allOps {
		grouped[op.tag] = append(grouped[op.tag], op)
	}
	for tag, file := range tagFile {
		files[file] = genClientFile(grouped[tag])
	}
	if aaSpec != nil {
		files["vsi.go"] = genVSI(aaSpec, schemas, openEmitted)
	}

	for _, name := range mapKeys(files) {
		if err := write(filepath.Join(out, name), files[name]); err != nil {
			return err
		}
	}
	return nil
}
