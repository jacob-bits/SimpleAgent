package api

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const specFile = "../../api/openapi.yaml"

func TestAPIOperationsValid(t *testing.T) {
	if err := validateAPIOperations(); err != nil {
		t.Fatalf("validateAPIOperations: %v", err)
	}
}

func TestOpenAPISpecUpToDate(t *testing.T) {
	got, err := openAPISpec()
	if err != nil {
		t.Fatalf("openAPISpec: %v", err)
	}

	if os.Getenv("UPDATE_OPENAPI") == "1" {
		if err := os.MkdirAll(filepath.Dir(specFile), 0o750); err != nil {
			t.Fatalf("create spec directory: %v", err)
		}
		// The artifact is committed and keeps the repository's normal file mode.
		if err := os.WriteFile(specFile, got, 0o644); err != nil { //nolint:gosec // committed generated artifact
			t.Fatalf("write spec: %v", err)
		}
		return
	}

	want, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatalf("read spec (run `make api-spec`): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is stale; run `make api-spec`", specFile)
	}
}

func TestOpenAPIDocumentWellFormed(t *testing.T) {
	doc, err := openAPIDocument()
	if err != nil {
		t.Fatalf("openAPIDocument: %v", err)
	}
	if doc.OpenAPI != openAPIVersion {
		t.Fatalf("openapi = %q, want %q", doc.OpenAPI, openAPIVersion)
	}
	if len(doc.Paths) != 7 {
		t.Fatalf("paths = %d, want 7", len(doc.Paths))
	}
	if _, ok := doc.Components.SecuritySchemes["bearerAuth"]; !ok {
		t.Fatal("missing bearerAuth security scheme")
	}
	if len(doc.Security) != 1 {
		t.Fatalf("global security = %v, want one scheme", doc.Security)
	}

	seen := make(map[string]struct{})
	for path, item := range doc.Paths {
		for method, op := range item {
			if op.OperationID == "" {
				t.Fatalf("%s %s has no operationId", method, path)
			}
			if _, ok := seen[op.OperationID]; ok {
				t.Fatalf("duplicate operationId %q", op.OperationID)
			}
			seen[op.OperationID] = struct{}{}
			if len(op.Responses) == 0 {
				t.Fatalf("%s %s has no responses", method, path)
			}
		}
	}
}

func TestOpenAPISpecRefsResolve(t *testing.T) {
	raw, err := openAPISpec()
	if err != nil {
		t.Fatalf("openAPISpec: %v", err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(raw, &document); err != nil {
		t.Fatalf("unmarshal spec: %v", err)
	}

	schemas, ok := document["components"].(map[string]any)["schemas"].(map[string]any)
	if !ok {
		t.Fatalf("components.schemas missing: %T", document["components"])
	}
	for _, ref := range collectRefs(document) {
		const prefix = "#/components/schemas/"
		if !strings.HasPrefix(ref, prefix) {
			t.Fatalf("external ref %q", ref)
		}
		name := strings.TrimPrefix(ref, prefix)
		if _, ok := schemas[name]; !ok {
			t.Fatalf("ref %q does not resolve", ref)
		}
	}
}

func collectRefs(value any) []string {
	var refs []string
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if key == "$ref" {
				if ref, ok := item.(string); ok {
					refs = append(refs, ref)
				}
				continue
			}
			refs = append(refs, collectRefs(item)...)
		}
	case []any:
		for _, item := range v {
			refs = append(refs, collectRefs(item)...)
		}
	}
	return refs
}

func TestOpenAPISpecDeterministic(t *testing.T) {
	first, err := openAPISpec()
	if err != nil {
		t.Fatalf("first spec: %v", err)
	}
	second, err := openAPISpec()
	if err != nil {
		t.Fatalf("second spec: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("OpenAPI document is not deterministic")
	}
}

func TestSchemaRequiredFields(t *testing.T) {
	doc, err := openAPIDocument()
	if err != nil {
		t.Fatalf("openAPIDocument: %v", err)
	}

	run, ok := doc.Components.Schemas["Run"].(map[string]any)
	if !ok {
		t.Fatalf("Run schema is %T", doc.Components.Schemas["Run"])
	}
	required, ok := run["required"].([]string)
	if !ok {
		t.Fatalf("Run.required is %T", run["required"])
	}
	for _, name := range []string{"id", "status", "input", "created_at"} {
		if !slices.Contains(required, name) {
			t.Fatalf("Run.required = %v, missing %q", required, name)
		}
	}
	if slices.Contains(required, "answer") {
		t.Fatalf("Run.required = %v, answer must be optional", required)
	}

	status, ok := doc.Components.Schemas["Status"].(map[string]any)
	if !ok {
		t.Fatalf("Status schema is %T", doc.Components.Schemas["Status"])
	}
	statusRequired, ok := status["required"].([]string)
	if !ok || !slices.Equal(statusRequired, []string{"status"}) {
		t.Fatalf("Status.required = %v, want [status]", status["required"])
	}
}

func TestOpenAPISecurityAndSSE(t *testing.T) {
	doc, err := openAPIDocument()
	if err != nil {
		t.Fatalf("openAPIDocument: %v", err)
	}

	create := doc.Paths["/v1/runs"]["post"]
	if create.Security != nil {
		t.Fatal("createRun should inherit the global security requirement")
	}

	for _, op := range apiOperations {
		if op.Auth {
			continue
		}
		specOp := doc.Paths[op.Group+op.Path][strings.ToLower(op.Method)]
		if specOp.Security == nil || len(*specOp.Security) != 0 {
			t.Fatalf("%s security = %v, want explicit empty list", op.ID, specOp.Security)
		}
	}

	events := doc.Paths["/v1/runs/{id}/events"]["get"]
	if events.XSSEEventSchema != "#/components/schemas/Event" {
		t.Fatalf("events x-sse-event-schema = %q", events.XSSEEventSchema)
	}
}

type openAPIValidDTO struct {
	Name     string `json:"name"`
	Optional string `json:"optional,omitempty"`
	Hidden   string `json:"-"`
}

type openAPIUntaggedDTO struct {
	Name string
}

type openAPIEmptyNameDTO struct {
	Value string `json:",omitempty"`
}

type openAPIBadPointerDTO struct {
	Name *string `json:"name"`
}

type openAPIBadMapDTO struct {
	Values map[string]string `json:"values"`
}

func minimalOperation() apiOperation {
	return apiOperation{
		ID:      "probe",
		Method:  http.MethodGet,
		Path:    "/probe",
		Bind:    func(*Server) http.HandlerFunc { return func(http.ResponseWriter, *http.Request) {} },
		Summary: "probe",
		Tag:     "runs",
		Responses: []apiResponse{
			{Status: http.StatusOK, Description: "ok", Schema: refSchema("Status")},
		},
	}
}

func TestValidateOperations(t *testing.T) {
	valid := minimalOperation()
	if err := validateOperations([]apiOperation{valid}); err != nil {
		t.Fatalf("valid operation rejected: %v", err)
	}

	tests := []struct {
		name string
		ops  []apiOperation
	}{
		{
			name: "empty id",
			ops:  func() []apiOperation { op := minimalOperation(); op.ID = ""; return []apiOperation{op} }(),
		},
		{
			name: "duplicate id",
			ops: func() []apiOperation {
				first := minimalOperation()
				second := minimalOperation()
				second.Path = "/other"
				return []apiOperation{first, second}
			}(),
		},
		{
			name: "empty method",
			ops:  func() []apiOperation { op := minimalOperation(); op.Method = ""; return []apiOperation{op} }(),
		},
		{
			name: "bad group",
			ops:  func() []apiOperation { op := minimalOperation(); op.Group = "/v2"; return []apiOperation{op} }(),
		},
		{
			name: "path without slash",
			ops:  func() []apiOperation { op := minimalOperation(); op.Path = "probe"; return []apiOperation{op} }(),
		},
		{
			name: "duplicate route",
			ops: func() []apiOperation {
				second := minimalOperation()
				second.ID = "probe2"
				return []apiOperation{minimalOperation(), second}
			}(),
		},
		{
			name: "nil handler",
			ops:  func() []apiOperation { op := minimalOperation(); op.Bind = nil; return []apiOperation{op} }(),
		},
		{
			name: "empty tag",
			ops:  func() []apiOperation { op := minimalOperation(); op.Tag = ""; return []apiOperation{op} }(),
		},
		{
			name: "unknown tag",
			ops:  func() []apiOperation { op := minimalOperation(); op.Tag = "unknown"; return []apiOperation{op} }(),
		},
		{
			name: "no responses",
			ops:  func() []apiOperation { op := minimalOperation(); op.Responses = nil; return []apiOperation{op} }(),
		},
		{
			name: "invalid status",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Responses = []apiResponse{{Status: 99, Schema: refSchema("ErrorResponse")}}
				return []apiOperation{op}
			}(),
		},
		{
			name: "duplicate status",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Responses = []apiResponse{
					{Status: http.StatusOK, Schema: refSchema("Status")},
					{Status: http.StatusOK, Schema: refSchema("Status")},
				}
				return []apiOperation{op}
			}(),
		},
		{
			name: "no success status",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Responses = []apiResponse{{Status: http.StatusBadRequest, Schema: refSchema("ErrorResponse")}}
				return []apiOperation{op}
			}(),
		},
		{
			name: "unknown response schema",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Responses = []apiResponse{{Status: http.StatusOK, Schema: refSchema("Unknown")}}
				return []apiOperation{op}
			}(),
		},
		{
			name: "unknown request schema",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Request = &apiRequestBody{Schema: "Unknown"}
				return []apiOperation{op}
			}(),
		},
		{
			name: "unsupported parameter location",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Params = []apiParameter{{In: "cookie", Name: "session", Schema: scalarSchema("string")}}
				return []apiOperation{op}
			}(),
		},
		{
			name: "path parameter not required",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Path = "/probe/{id}"
				op.Params = []apiParameter{{In: "path", Name: "id", Schema: scalarSchema("string")}}
				return []apiOperation{op}
			}(),
		},
		{
			name: "missing path parameter",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Path = "/probe/{id}"
				return []apiOperation{op}
			}(),
		},
		{
			name: "extra path parameter",
			ops: func() []apiOperation {
				op := minimalOperation()
				op.Params = []apiParameter{{In: "path", Name: "id", Required: true, Schema: scalarSchema("string")}}
				return []apiOperation{op}
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateOperations(tt.ops); err == nil {
				t.Fatal("validateOperations accepted an invalid operation")
			}
		})
	}
}

func TestBuildObjectSchema(t *testing.T) {
	schema, err := buildObjectSchema(reflect.TypeOf(openAPIValidDTO{}))
	if err != nil {
		t.Fatalf("buildObjectSchema: %v", err)
	}
	required, ok := schema["required"].([]string)
	if !ok || !slices.Equal(required, []string{"name"}) {
		t.Fatalf("required = %v, want [name]", schema["required"])
	}
	properties := schema["properties"].(map[string]any)
	if _, ok := properties["hidden"]; ok {
		t.Fatal("json:\"-\" field must be skipped")
	}
	if _, ok := properties["optional"]; !ok {
		t.Fatal("optional field is missing")
	}

	tests := []struct {
		name string
		typ  reflect.Type
	}{
		{name: "not a struct", typ: reflect.TypeOf(1)},
		{name: "missing json tag", typ: reflect.TypeOf(openAPIUntaggedDTO{})},
		{name: "empty json name", typ: reflect.TypeOf(openAPIEmptyNameDTO{})},
		{name: "pointer without omitempty", typ: reflect.TypeOf(openAPIBadPointerDTO{})},
		{name: "unsupported field type", typ: reflect.TypeOf(openAPIBadMapDTO{})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := buildObjectSchema(tt.typ); err == nil {
				t.Fatal("buildObjectSchema accepted an invalid struct")
			}
		})
	}
}

func TestSchemaForType(t *testing.T) {
	tests := []struct {
		name    string
		typ     reflect.Type
		wantRef string
		wantErr bool
	}{
		{name: "string", typ: reflect.TypeOf("")},
		{name: "bool", typ: reflect.TypeOf(true)},
		{name: "int", typ: reflect.TypeOf(1)},
		{name: "int64", typ: reflect.TypeOf(int64(1))},
		{name: "time", typ: reflect.TypeOf(time.Time{})},
		{name: "slice", typ: reflect.TypeOf([]string{})},
		{name: "pointer", typ: reflect.TypeOf((*string)(nil))},
		{name: "registered struct", typ: reflect.TypeOf(runDTO{}), wantRef: "Run"},
		{name: "unregistered struct", typ: reflect.TypeOf(openAPIValidDTO{}), wantErr: true},
		{name: "map", typ: reflect.TypeOf(map[string]string{}), wantErr: true},
		{name: "interface", typ: reflect.TypeOf((*any)(nil)).Elem(), wantErr: true},
		{name: "float", typ: reflect.TypeOf(1.5), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema, err := schemaForType(tt.typ)
			if tt.wantErr {
				if err == nil {
					t.Fatal("schemaForType accepted an unsupported type")
				}
				return
			}
			if err != nil {
				t.Fatalf("schemaForType: %v", err)
			}
			m, ok := schema.(map[string]any)
			if !ok {
				t.Fatalf("schema = %T", schema)
			}
			if tt.wantRef != "" && m["$ref"] != "#/components/schemas/"+tt.wantRef {
				t.Fatalf("schema = %v, want ref %s", m, tt.wantRef)
			}
		})
	}

	if _, ok := schemaNameForType(reflect.TypeOf(openAPIValidDTO{})); ok {
		t.Fatal("unregistered type has a schema name")
	}
}

func TestSchemaForUse(t *testing.T) {
	tests := []struct {
		name    string
		use     apiSchema
		wantErr bool
	}{
		{name: "ref", use: refSchema("Run")},
		{name: "one of", use: apiSchema{OneOf: []string{"Run", "Status"}}},
		{name: "scalar", use: apiSchema{Type: "integer", Format: "int64", Minimum: intPtr(1), Maximum: intPtr(2), Default: intPtr(1), MaxLength: intPtr(3)}},
		{name: "empty", use: apiSchema{}, wantErr: true},
		{name: "unknown ref", use: refSchema("Unknown"), wantErr: true},
		{name: "unknown one of", use: apiSchema{OneOf: []string{"Unknown"}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema, err := schemaForUse(tt.use)
			if tt.wantErr {
				if err == nil {
					t.Fatal("schemaForUse accepted an invalid schema")
				}
				return
			}
			if err != nil {
				t.Fatalf("schemaForUse: %v", err)
			}
			if len(schema) == 0 {
				t.Fatal("schemaForUse returned an empty schema")
			}
		})
	}
}

func TestBuildSpecOperationErrors(t *testing.T) {
	if _, err := buildSpecOperation(minimalOperation()); err != nil {
		t.Fatalf("buildSpecOperation: %v", err)
	}

	tests := []struct {
		name string
		op   apiOperation
	}{
		{
			name: "unknown request schema",
			op: func() apiOperation {
				op := minimalOperation()
				op.Request = &apiRequestBody{Schema: "Unknown"}
				return op
			}(),
		},
		{
			name: "unknown response schema",
			op: func() apiOperation {
				op := minimalOperation()
				op.Responses = []apiResponse{{Status: http.StatusOK, Schema: refSchema("Unknown")}}
				return op
			}(),
		},
		{
			name: "unknown parameter schema",
			op: func() apiOperation {
				op := minimalOperation()
				op.Params = []apiParameter{{In: "query", Name: "q", Schema: refSchema("Unknown")}}
				return op
			}(),
		},
		{
			name: "empty response schema",
			op: func() apiOperation {
				op := minimalOperation()
				op.Responses = []apiResponse{{Status: http.StatusOK}}
				return op
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := buildSpecOperation(tt.op); err == nil {
				t.Fatal("buildSpecOperation accepted an invalid operation")
			}
		})
	}
}
