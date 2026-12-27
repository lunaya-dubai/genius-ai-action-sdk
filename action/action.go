// Package action is the SDK for writing GenAI runtime action binaries.
//
// Action process I/O contract:
//
//   - input:  one JSON object whose keys are input param names (matching the
//     action's input schema / Go struct json tags), read from stdin by default
//   - output: one JSON object matching the action's output schema, written to
//     stdout by default
//   - stderr: diagnostics (surfaced by the runtime on failure)
//   - exit 0 on success
//
// Cluster / Argo: set GENAI_INPUT_FILE and/or GENAI_OUTPUT_FILE to use paths
// instead of stdin/stdout (scratch images have no shell to pipe JSON).
//
// Schema discovery: pass --describe to print a [Document] JSON object on stdout
// (no handler invocation). Use [Main] so both modes are wired from the same
// In/Out types.
//
//	func main() {
//		action.Main(action.Meta{Name: "Echo", Description: "echo input"},
//			func(ctx context.Context, in Input) (Output, error) {
//				return Output{OK: true}, nil
//			})
//	}
package action

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

const DescribeFlag = "--describe"

// Env var names for file-based I/O (Argo Workflows / scratch images).
const (
	EnvInputFile  = "GENAI_INPUT_FILE"
	EnvOutputFile = "GENAI_OUTPUT_FILE"
)

var emptyObjectSchema = json.RawMessage(`{"type":"object","additionalProperties":false}`)

// Meta is catalog metadata for an action binary.
type Meta struct {
	Name        string `json:"name"`
	Version     string `json:"version,omitempty"`
	Description string `json:"description,omitempty"`
	// Categories are ordered palette labels. The first entry is primary; later
	// entries are optional secondary sections the UI may also show.
	Categories []string `json:"categories,omitempty"`
	// IconURL is an optional public http(s) image for the palette and canvas.
	IconURL string `json:"icon_url,omitempty"`
	// Resources declares what one container of this action needs. The runtime
	// sizes the pod from it and bills the org for it. Zero values fall back to
	// the platform default profile.
	Resources Resources `json:"resources,omitempty"`
}

// Resources is an action's compute footprint for a single container.
//
// The runtime sets the container request to the declared profile (this is the
// floor the org is always charged for, and what ResourceQuota accounting uses)
// and the limit to the profile scaled by the platform burst factor, so a step
// may exceed its reservation and be billed for the excess.
type Resources struct {
	// CPU is the request in millicores (e.g. 250 = 0.25 CPU). Default 100.
	CPU int64 `json:"cpu_milli,omitempty"`
	// Memory is the request in MiB. Default 256.
	Memory int64 `json:"memory_mib,omitempty"`
	// GPU is the number of accelerators to request. 0 means none.
	GPU int64 `json:"gpu,omitempty"`
	// GPUType is the accelerator resource name suffix, e.g. "nvidia.com/gpu".
	// Empty means the platform default accelerator resource.
	GPUType string `json:"gpu_type,omitempty"`
}

// NormalizeResources fills zero fields from the platform default profile and
// clamps negative or absurd values. It does not apply the burst factor: the
// caller owns that policy.
func NormalizeResources(r Resources) (Resources, error) {
	if r.CPU < 0 || r.Memory < 0 || r.GPU < 0 {
		return Resources{}, fmt.Errorf("resources cannot be negative (cpu_milli=%d memory_mib=%d gpu=%d)", r.CPU, r.Memory, r.GPU)
	}
	if r.CPU == 0 {
		r.CPU = DefaultResources.CPU
	}
	if r.Memory == 0 {
		r.Memory = DefaultResources.Memory
	}
	if r.GPUType != "" {
		if _, err := url.Parse("scheme://" + r.GPUType); err != nil || !strings.Contains(r.GPUType, "/") {
			return Resources{}, fmt.Errorf("gpu_type %q must be a qualified resource name (domain/name)", r.GPUType)
		}
	}
	return r, nil
}

// DefaultResources is the profile applied when an action declares none.
// Deliberately small: an action that needs more should say so.
var DefaultResources = Resources{CPU: 100, Memory: 256}

// Document is the machine-readable describe payload printed for --describe.
type Document struct {
	Name         string          `json:"name"`
	Version      string          `json:"version,omitempty"`
	Description  string          `json:"description,omitempty"`
	Categories   []string        `json:"categories,omitempty"`
	IconURL      string          `json:"icon_url,omitempty"`
	Resources    Resources       `json:"resources,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema"`
	OutputSchema json.RawMessage `json:"output_schema"`
}

// FileRef is a file port on an action signature / wire payload.
// LocalPath is reserved for runtime staging and is omitted from JSON.
type FileRef struct {
	URI       string `json:"uri,omitempty"`
	Name      string `json:"name,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
	LocalPath string `json:"-"`
}

// SecretRef is an opaque secret handle. Values are never echoed by the runtime.
type SecretRef struct {
	ID string `json:"id"`
}

// DecodeArgs reads a single JSON object from r into T.
func DecodeArgs[T any](r io.Reader) (T, error) {
	var out T
	dec := json.NewDecoder(r)
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("decode action input: %w", err)
	}
	return out, nil
}

// WriteOutput writes v as a single JSON object to w.
func WriteOutput(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode action output: %w", err)
	}
	return nil
}

// SchemaFor infers a JSON Schema from a Go value's type.
// Nil yields an empty object schema. FileRef and SecretRef get x-genai.kind metadata.
//
// Closed string sets: add enum:"a,b,c" on a string field (comma-separated, trimmed).
// Values are injected as JSON Schema "enum" after inference; validation rejects other
// strings on describe/run.
//
// Mode-dependent fields: add when:"disc=v1,v2" so the canvas can hide unused
// properties. Emitted as x-genai.when on that property (field + in).
//
// Platform resource types: add platform:"decision_ref" (or any id from
// genius/types/v1/registry.json). Emits the matching JSON Schema wire shape and
// x-platform-type so the workflow canvas can show typed Action pins.
func SchemaFor(v any) (json.RawMessage, error) {
	if v == nil {
		return append(json.RawMessage(nil), emptyObjectSchema...), nil
	}
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	schema, err := jsonschema.ForType(t, &jsonschema.ForOptions{
		TypeSchemas: typeSchemas(),
	})
	if err != nil {
		return nil, err
	}
	discs := map[string]struct{}{}
	if err := applySchemaTags(t, schema, discs); err != nil {
		return nil, err
	}
	if len(discs) > 1 {
		names := make([]string, 0, len(discs))
		for n := range discs {
			names = append(names, n)
		}
		slices.Sort(names)
		return nil, fmt.Errorf("when tags name multiple discriminators: %s", strings.Join(names, ", "))
	}
	return json.Marshal(schema)
}

// applySchemaTags walks exported struct fields and applies enum:"a,b,c",
// when:"disc=v1,v2", and platform:"decision_ref" onto matching schema properties.
// Anonymous embeddings share the parent property map; named nested structs
// recurse into their property schema.
func applySchemaTags(t reflect.Type, schema *jsonschema.Schema, discs map[string]struct{}) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || schema == nil {
		return nil
	}
	if schema.Properties == nil {
		schema.Properties = map[string]*jsonschema.Schema{}
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous {
			if err := applySchemaTags(f.Type, schema, discs); err != nil {
				return err
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		name := jsonFieldName(f)
		if name == "" || name == "-" {
			continue
		}
		prop := schema.Properties[name]
		platformTag := strings.TrimSpace(f.Tag.Get("platform"))
		if platformTag != "" {
			if _, err := applyPlatformTag(f.Name, platformTag, &prop); err != nil {
				return err
			}
			schema.Properties[name] = prop
		}
		enumTag := strings.TrimSpace(f.Tag.Get("enum"))
		if enumTag != "" {
			vals, err := parseCommaList(enumTag)
			if err != nil {
				return fmt.Errorf("field %s enum: %w", f.Name, err)
			}
			if prop == nil {
				prop = &jsonschema.Schema{Type: "string"}
				schema.Properties[name] = prop
			}
			anyVals := make([]any, len(vals))
			for i, v := range vals {
				anyVals[i] = v
			}
			prop.Enum = anyVals
		}
		whenTag := strings.TrimSpace(f.Tag.Get("when"))
		if whenTag != "" {
			disc, vals, err := parseWhenTag(whenTag)
			if err != nil {
				return fmt.Errorf("field %s: %w", f.Name, err)
			}
			if disc == name {
				return fmt.Errorf("field %s: when tag cannot target itself", f.Name)
			}
			discs[disc] = struct{}{}
			if prop == nil {
				prop = &jsonschema.Schema{}
				schema.Properties[name] = prop
			}
			mergeXGenai(prop, "when", map[string]any{"field": disc, "in": vals})
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && schema.Properties[name] != nil && platformTag == "" {
			if err := applySchemaTags(ft, schema.Properties[name], discs); err != nil {
				return err
			}
		}
	}
	return nil
}

func jsonFieldName(f reflect.StructField) string {
	tag := f.Tag.Get("json")
	if tag == "" {
		return f.Name
	}
	name, _, _ := strings.Cut(tag, ",")
	return name
}

func parseCommaList(tag string) ([]string, error) {
	parts := strings.Split(tag, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		v := strings.TrimSpace(p)
		if v == "" {
			return nil, fmt.Errorf("empty value")
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty")
	}
	return out, nil
}

func parseWhenTag(tag string) (field string, values []string, err error) {
	idx := strings.Index(tag, "=")
	if idx <= 0 {
		return "", nil, fmt.Errorf("when tag must be field=v1,v2")
	}
	field = strings.TrimSpace(tag[:idx])
	if field == "" {
		return "", nil, fmt.Errorf("when tag has empty discriminator")
	}
	values, err = parseCommaList(tag[idx+1:])
	if err != nil {
		return "", nil, fmt.Errorf("when tag: %w", err)
	}
	return field, values, nil
}

func mergeXGenai(prop *jsonschema.Schema, key string, val any) {
	if prop.Extra == nil {
		prop.Extra = map[string]any{}
	}
	raw, ok := prop.Extra["x-genai"]
	m, _ := raw.(map[string]any)
	if !ok || m == nil {
		m = map[string]any{}
		prop.Extra["x-genai"] = m
	}
	m[key] = val
}

// Describe builds a [Document] from meta and the In/Out type parameters.
func Describe[In, Out any](meta Meta) (Document, error) {
	var in In
	var out Out
	inSchema, err := SchemaFor(in)
	if err != nil {
		return Document{}, fmt.Errorf("input schema: %w", err)
	}
	outSchema, err := SchemaFor(out)
	if err != nil {
		return Document{}, fmt.Errorf("output schema: %w", err)
	}
	icon, err := NormalizeIconURL(meta.IconURL)
	if err != nil {
		return Document{}, err
	}
	res, err := NormalizeResources(meta.Resources)
	if err != nil {
		return Document{}, err
	}
	return Document{
		Name:         meta.Name,
		Version:      meta.Version,
		Description:  meta.Description,
		Categories:   NormalizeCategories(meta.Categories),
		IconURL:      icon,
		Resources:    res,
		InputSchema:  inSchema,
		OutputSchema: outSchema,
	}, nil
}

// NormalizeIconURL trims an optional icon URL. Empty is valid. A non-empty
// value must be an http or https URL with a host and no userinfo.
func NormalizeIconURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return "", fmt.Errorf("icon URL must be an http(s) URL with no userinfo")
	}
	return raw, nil
}

// NormalizeCategories trims empties, keeps order, and dedupes case-sensitively.
func NormalizeCategories(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, c := range in {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Main handles --describe or runs the action handler against stdin/stdout
// (or GENAI_INPUT_FILE / GENAI_OUTPUT_FILE when set).
func Main[In, Out any](meta Meta, fn func(context.Context, In) (Out, error)) {
	if wantsDescribe(os.Args[1:]) {
		doc, err := Describe[In, Out](meta)
		if err != nil {
			fail(err)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(doc); err != nil {
			fail(err)
		}
		return
	}
	run(fn)
}

// run reads JSON input, validates it against the inferred input schema, invokes
// fn, validates the output against the inferred output schema, and writes JSON.
// By default it uses stdin/stdout. When GENAI_INPUT_FILE / GENAI_OUTPUT_FILE
// are set, those paths are used instead (for Argo / scratch images).
// On error it prints the message to stderr and exits with status 1.
func run[In, Out any](fn func(context.Context, In) (Out, error)) {
	ctx := context.Background()
	inR, inCloser, err := openInput()
	if err != nil {
		fail(err)
	}
	if inCloser != nil {
		defer inCloser.Close()
	}
	rawIn, err := io.ReadAll(inR)
	if err != nil {
		fail(fmt.Errorf("read input: %w", err))
	}
	inSchema, err := SchemaFor(*new(In))
	if err != nil {
		fail(fmt.Errorf("input schema: %w", err))
	}
	if err := validateRawAgainstSchema(inSchema, rawIn); err != nil {
		fail(fmt.Errorf("input schema validation: %w", err))
	}
	var in In
	if err := json.Unmarshal(rawIn, &in); err != nil {
		fail(fmt.Errorf("decode action input: %w", err))
	}
	out, err := fn(ctx, in)
	if err != nil {
		fail(err)
	}
	rawOut, err := json.Marshal(out)
	if err != nil {
		fail(fmt.Errorf("encode action output: %w", err))
	}
	outSchema, err := SchemaFor(*new(Out))
	if err != nil {
		fail(fmt.Errorf("output schema: %w", err))
	}
	if err := validateRawAgainstSchema(outSchema, rawOut); err != nil {
		fail(fmt.Errorf("output schema validation: %w", err))
	}
	outW, outCloser, err := openOutput()
	if err != nil {
		fail(err)
	}
	if outCloser != nil {
		defer outCloser.Close()
	}
	if _, err := outW.Write(append(rawOut, '\n')); err != nil {
		fail(fmt.Errorf("write action output: %w", err))
	}
}

func validateRawAgainstSchema(schemaJSON, instanceJSON json.RawMessage) error {
	if len(schemaJSON) == 0 {
		return nil
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		return fmt.Errorf("decode schema: %w", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return fmt.Errorf("resolve schema: %w", err)
	}
	var instance any
	if err := json.Unmarshal(instanceJSON, &instance); err != nil {
		return fmt.Errorf("decode instance: %w", err)
	}
	return resolved.Validate(instance)
}

func openInput() (io.Reader, io.Closer, error) {
	path := os.Getenv(EnvInputFile)
	if path == "" {
		return os.Stdin, nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s (%s): %w", EnvInputFile, path, err)
	}
	return f, f, nil
}

func openOutput() (io.Writer, io.Closer, error) {
	path := os.Getenv(EnvOutputFile)
	if path == "" {
		return os.Stdout, nil, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, fmt.Errorf("create %s (%s): %w", EnvOutputFile, path, err)
	}
	return f, f, nil
}

func wantsDescribe(args []string) bool {
	for _, a := range args {
		if a == DescribeFlag {
			return true
		}
	}
	return false
}

// EnvTerminationMessagePath overrides the file that carries an action's error
// to the workflow engine. Unset, it is the Kubernetes default.
const EnvTerminationMessagePath = "GENAI_TERMINATION_MESSAGE_PATH"

// defaultTerminationMessagePath is where Kubernetes reads a container's
// termination message. The workflow engine shows that message as the step's
// error; without it the step reads only "exit code 1".
const defaultTerminationMessagePath = "/dev/termination-log"

// maxTerminationMessageBytes is well under Kubernetes' 4096-byte limit.
const maxTerminationMessageBytes = 3500

// WriteTerminationMessage records msg as this container's termination message,
// so the workflow engine reports the real reason for a failure. It only writes
// when the file already exists (it does in a pod), so a local run is unaffected.
func WriteTerminationMessage(msg string) {
	path := os.Getenv(EnvTerminationMessagePath)
	if path == "" {
		path = defaultTerminationMessagePath
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(truncateUTF8(msg, maxTerminationMessageBytes)), 0o644)
}

// truncateUTF8 cuts s to at most max bytes without splitting a character.
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func fail(err error) {
	msg := err.Error()
	fmt.Fprintln(os.Stderr, msg)
	WriteTerminationMessage(msg)
	os.Exit(1)
}

func typeSchemas() map[reflect.Type]*jsonschema.Schema {
	return map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[FileRef]():   fileRefSchema(),
		reflect.TypeFor[SecretRef](): secretRefSchema(),
	}
}

func falseSchema() *jsonschema.Schema {
	return &jsonschema.Schema{Not: &jsonschema.Schema{}}
}

func fileRefSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type: "object",
		Properties: map[string]*jsonschema.Schema{
			"uri":       {Type: "string", Description: "URI or staged path of the file"},
			"name":      {Type: "string", Description: "Display or base file name"},
			"mediaType": {Type: "string", Description: "IANA media type"},
		},
		AdditionalProperties: falseSchema(),
		Extra: map[string]any{
			"x-genai": map[string]any{"kind": "file"},
		},
	}
}

func secretRefSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type: "object",
		Properties: map[string]*jsonschema.Schema{
			"id": {Type: "string", Description: "Secret identifier"},
		},
		Required:             []string{"id"},
		AdditionalProperties: falseSchema(),
		Extra: map[string]any{
			"x-genai": map[string]any{"kind": "secret"},
		},
	}
}
