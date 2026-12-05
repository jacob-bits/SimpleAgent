package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"simpleagent/internal/agent"
	"simpleagent/internal/run"
	"simpleagent/internal/runmgr"
	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
)

// responseSpecValidator checks real HTTP responses against the committed
// OpenAPI document. It intentionally supports only the schema subset emitted
// by internal/api; anything outside that subset fails loudly.
type responseSpecValidator struct {
	document map[string]any
	schemas  map[string]any
}

func loadSpecValidator(t *testing.T) *responseSpecValidator {
	t.Helper()
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(raw, &document); err != nil {
		t.Fatalf("unmarshal spec: %v", err)
	}
	components := mustMap(t, document["components"], "components")
	schemas := mustMap(t, components["schemas"], "components.schemas")
	return &responseSpecValidator{document: document, schemas: schemas}
}

func (v *responseSpecValidator) validateResponse(t *testing.T, method, path string, status int, body []byte) {
	t.Helper()
	paths := mustMap(t, v.document["paths"], "paths")
	item := mustMap(t, paths[path], "paths."+path)
	op := mustMap(t, item[strings.ToLower(method)], "paths."+path+"."+method)
	responses := mustMap(t, op["responses"], "responses")
	response := mustMap(t, responses[strconv.Itoa(status)], "responses."+strconv.Itoa(status))
	content := mustMap(t, response["content"], "content")
	media := mustMap(t, content["application/json"], "content.application/json")
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("%s %s: decode response: %v (%s)", method, path, err, body)
	}
	if err := v.validate(media["schema"], value, "$", 0); err != nil {
		t.Fatalf("%s %s %d does not match %s: %v\nbody: %s", method, path, status, path, err, body)
	}
}

func (v *responseSpecValidator) validateSchema(t *testing.T, name string, body []byte) {
	t.Helper()
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("decode %s body: %v (%s)", name, err, body)
	}
	if err := v.validate(v.schemas[name], value, "$", 0); err != nil {
		t.Fatalf("%s does not match schema %s: %v", name, name, err)
	}
}

func (v *responseSpecValidator) validate(schema any, value any, path string, depth int) error {
	if depth > 64 {
		return fmt.Errorf("%s: schema nesting is too deep", path)
	}
	schemaMap, ok := schema.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: schema is %T", path, schema)
	}
	if ref, ok := schemaMap["$ref"].(string); ok {
		const prefix = "#/components/schemas/"
		if !strings.HasPrefix(ref, prefix) {
			return fmt.Errorf("%s: unsupported ref %q", path, ref)
		}
		target, ok := v.schemas[strings.TrimPrefix(ref, prefix)]
		if !ok {
			return fmt.Errorf("%s: unresolved ref %q", path, ref)
		}
		return v.validate(target, value, path, depth+1)
	}
	if oneOf, ok := schemaMap["oneOf"].([]any); ok {
		matches := 0
		for _, candidate := range oneOf {
			if err := v.validate(candidate, value, path, depth+1); err == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: matched %d oneOf schemas, want exactly 1", path, matches)
		}
		return nil
	}

	if want, ok := schemaMap["type"].(string); ok {
		if err := checkJSONType(want, value, path); err != nil {
			return err
		}
	}
	if format, ok := schemaMap["format"].(string); ok && format == "date-time" {
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("%s: want date-time string, got %T", path, value)
		}
		if _, err := time.Parse(time.RFC3339Nano, text); err != nil {
			return fmt.Errorf("%s: invalid date-time %q: %w", path, text, err)
		}
	}
	if maxLength, ok := schemaMap["maxLength"].(int); ok {
		text, ok := value.(string)
		if !ok || len(text) > maxLength {
			return fmt.Errorf("%s: string does not satisfy maxLength %d", path, maxLength)
		}
	}
	if minimum, ok := schemaMap["minimum"].(int); ok {
		number, ok := value.(float64)
		if !ok || number < float64(minimum) {
			return fmt.Errorf("%s: number does not satisfy minimum %d", path, minimum)
		}
	}
	if maximum, ok := schemaMap["maximum"].(int); ok {
		number, ok := value.(float64)
		if !ok || number > float64(maximum) {
			return fmt.Errorf("%s: number does not satisfy maximum %d", path, maximum)
		}
	}
	if enum, ok := schemaMap["enum"].([]any); ok {
		found := false
		for _, candidate := range enum {
			if reflect.DeepEqual(candidate, value) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value %v is not in enum", path, value)
		}
	}

	switch value := value.(type) {
	case map[string]any:
		return v.validateObject(schemaMap, value, path, depth)
	case []any:
		return v.validateArray(schemaMap, value, path, depth)
	}
	return nil
}

func (v *responseSpecValidator) validateObject(schema map[string]any, value map[string]any, path string, depth int) error {
	required, err := stringList(schema["required"])
	if err != nil {
		return fmt.Errorf("%s: required: %w", path, err)
	}
	for _, name := range required {
		if _, ok := value[name]; !ok {
			return fmt.Errorf("%s: missing required property %q", path, name)
		}
	}
	properties, err := optionalMap(schema["properties"])
	if err != nil {
		return fmt.Errorf("%s: properties: %w", path, err)
	}
	for name, item := range value {
		property, ok := properties[name]
		if ok {
			if err := v.validate(property, item, path+"."+name, depth+1); err != nil {
				return err
			}
			continue
		}
		additional, ok := schema["additionalProperties"].(bool)
		if ok && !additional {
			return fmt.Errorf("%s: unexpected property %q", path, name)
		}
	}
	return nil
}

func (v *responseSpecValidator) validateArray(schema map[string]any, value []any, path string, depth int) error {
	items, ok := schema["items"]
	if !ok {
		return fmt.Errorf("%s: array schema has no items", path)
	}
	for i, item := range value {
		if err := v.validate(items, item, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
			return err
		}
	}
	return nil
}

func checkJSONType(want string, value any, path string) error {
	switch want {
	case "object":
		if _, ok := value.(map[string]any); !ok {
			return fmt.Errorf("%s: want object, got %T", path, value)
		}
	case "array":
		if _, ok := value.([]any); !ok {
			return fmt.Errorf("%s: want array, got %T", path, value)
		}
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("%s: want string, got %T", path, value)
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s: want boolean, got %T", path, value)
		}
	case "integer":
		number, ok := value.(float64)
		if !ok || math.Trunc(number) != number {
			return fmt.Errorf("%s: want integer, got %v (%T)", path, value, value)
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return fmt.Errorf("%s: want number, got %T", path, value)
		}
	default:
		return fmt.Errorf("%s: unsupported type %q", path, want)
	}
	return nil
}

func stringList(value any) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	switch list := value.(type) {
	case []string:
		return list, nil
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("item is %T, want string", item)
			}
			out = append(out, text)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("value is %T", value)
	}
}

func optionalMap(value any) (map[string]any, error) {
	if value == nil {
		return map[string]any{}, nil
	}
	out, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("value is %T", value)
	}
	return out, nil
}

func mustMap(t *testing.T, value any, name string) map[string]any {
	t.Helper()
	out, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want map", name, value)
	}
	return out
}

func TestOpenAPIContractResponses(t *testing.T) {
	runner := &scriptedRunner{
		result: agent.Result{
			Answer: "Orion",
			Steps:  2,
			Reason: agent.StopFinalAnswer,
		},
		events: []agent.Event{
			{Kind: agent.EventStep, Step: 1},
			{Kind: agent.EventStop, Step: 2, StopReason: agent.StopFinalAnswer},
		},
	}
	ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}, mode: "key"})
	spec := loadSpecValidator(t)

	status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"question"}`)
	if status != http.StatusAccepted {
		t.Fatalf("create status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodPost, "/v1/runs", status, body)
	id := decodeRun(t, body)["id"].(string)

	waitStatus(t, ts, id, "succeeded")

	status, body = do(t, ts, http.MethodGet, "/v1/runs/"+id, "")
	if status != http.StatusOK {
		t.Fatalf("get status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodGet, "/v1/runs/{id}", status, body)

	status, body = do(t, ts, http.MethodGet, "/v1/runs?limit=10", "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodGet, "/v1/runs", status, body)

	status, body = do(t, ts, http.MethodPost, "/v1/runs/"+id+"/cancel", "")
	if status != http.StatusConflict {
		t.Fatalf("cancel terminal status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodPost, "/v1/runs/{id}/cancel", status, body)

	status, body = do(t, ts, http.MethodGet, "/v1/runs?limit=0", "")
	if status != http.StatusBadRequest {
		t.Fatalf("invalid limit status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodGet, "/v1/runs", status, body)

	status, body = do(t, ts, http.MethodGet, "/v1/runs/missing", "")
	if status != http.StatusNotFound {
		t.Fatalf("missing run status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodGet, "/v1/runs/{id}", status, body)

	status, body = do(t, ts, http.MethodPost, "/v1/runs", `{"input":"   "}`)
	if status != http.StatusBadRequest {
		t.Fatalf("empty input status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodPost, "/v1/runs", status, body)

	status, body = do(t, ts, http.MethodGet, "/healthz", "")
	if status != http.StatusOK {
		t.Fatalf("healthz status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodGet, "/healthz", status, body)

	status, body = do(t, ts, http.MethodGet, "/readyz", "")
	if status != http.StatusOK {
		t.Fatalf("readyz status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodGet, "/readyz", status, body)

	status, stream := do(t, ts, http.MethodGet, "/v1/runs/"+id+"/events", "")
	if status != http.StatusOK {
		t.Fatalf("events status = %d", status)
	}
	for _, event := range sseEvents(t, string(stream)) {
		spec.validateSchema(t, "Event", event)
	}
}

func TestOpenAPIContractAuthError(t *testing.T) {
	ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{err: errors.New("no key")})
	spec := loadSpecValidator(t)

	status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"question"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	spec.validateResponse(t, http.MethodPost, "/v1/runs", status, body)
}

// sseEvents extracts the JSON data payload from an SSE response body.
func sseEvents(t *testing.T, stream string) [][]byte {
	t.Helper()
	var events [][]byte
	for _, block := range strings.Split(stream, "\n\n") {
		for _, line := range strings.Split(block, "\n") {
			const prefix = "data: "
			if strings.HasPrefix(line, prefix) {
				events = append(events, []byte(strings.TrimPrefix(line, prefix)))
			}
		}
	}
	if len(events) == 0 {
		t.Fatalf("SSE stream has no data events:\n%s", stream)
	}
	return events
}

func TestOpenAPIContractErrorBodies(t *testing.T) {
	spec := loadSpecValidator(t)

	t.Run("request too large", func(t *testing.T) {
		ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "acme"}})
		body := `{"input":"` + strings.Repeat("x", 64<<10+1) + `"}`
		status, resp := do(t, ts, http.MethodPost, "/v1/runs", body)
		if status != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, body = %s", status, resp)
		}
		spec.validateResponse(t, http.MethodPost, "/v1/runs", status, resp)
	})

	t.Run("idempotency conflict", func(t *testing.T) {
		ts, _ := newServer(t, &scriptedRunner{}, fakeAuth{principal: run.Principal{TenantID: "acme"}})
		status, _, first := doWithHeaders(t, ts, http.MethodPost, "/v1/runs", `{"input":"first"}`, map[string]string{"Idempotency-Key": "contract-key"})
		if status != http.StatusAccepted {
			t.Fatalf("first status = %d, body = %s", status, first)
		}
		status, _, second := doWithHeaders(t, ts, http.MethodPost, "/v1/runs", `{"input":"second"}`, map[string]string{"Idempotency-Key": "contract-key"})
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("second status = %d, body = %s", status, second)
		}
		spec.validateResponse(t, http.MethodPost, "/v1/runs", status, second)
	})

	t.Run("idempotent replay", func(t *testing.T) {
		runner := &scriptedRunner{result: agent.Result{Answer: "ok", Reason: agent.StopFinalAnswer}}
		ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})
		headers := map[string]string{"Idempotency-Key": "replay-key"}
		status, _, first := doWithHeaders(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`, headers)
		if status != http.StatusAccepted {
			t.Fatalf("first status = %d, body = %s", status, first)
		}
		id := decodeRun(t, first)["id"].(string)
		waitStatus(t, ts, id, "succeeded")

		status, respHeaders, replayed := doWithHeaders(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`, headers)
		if status != http.StatusOK {
			t.Fatalf("replay status = %d, body = %s", status, replayed)
		}
		if respHeaders.Get("Idempotent-Replayed") != "true" {
			t.Fatalf("replay header = %q", respHeaders.Get("Idempotent-Replayed"))
		}
		spec.validateResponse(t, http.MethodPost, "/v1/runs", status, replayed)
	})

	t.Run("queue full", func(t *testing.T) {
		block := make(chan struct{})
		defer close(block)
		runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
		ts, _ := newServerWith(t, runmgr.Config{
			MaxConcurrent: 1,
			QueueSize:     1,
			RunTimeout:    5 * time.Second,
			Tenants:       map[string]runmgr.TenantPolicy{"acme": {}},
		}, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})

		if status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"first"}`); status != http.StatusAccepted {
			t.Fatalf("first status = %d, body = %s", status, body)
		}
		select {
		case <-runner.started:
		case <-time.After(2 * time.Second):
			t.Fatal("first run did not start")
		}
		if status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"second"}`); status != http.StatusAccepted {
			t.Fatalf("second status = %d, body = %s", status, body)
		}
		status, headers, body := doWithHeaders(t, ts, http.MethodPost, "/v1/runs", `{"input":"third"}`, nil)
		if status != http.StatusTooManyRequests {
			t.Fatalf("third status = %d, body = %s", status, body)
		}
		if headers.Get("Retry-After") == "" {
			t.Fatal("429 response is missing Retry-After")
		}
		spec.validateResponse(t, http.MethodPost, "/v1/runs", status, body)
	})

	t.Run("store unavailable", func(t *testing.T) {
		ts := newInstrumentedServer(t, brokenStore{Store: memory.New()}, nil)
		status, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, body = %s", status, body)
		}
		spec.validateResponse(t, http.MethodPost, "/v1/runs", status, body)
	})

	t.Run("readyz unavailable", func(t *testing.T) {
		ts := newInstrumentedServer(t, failingPingStore{Store: memory.New()}, nil)
		status, body := do(t, ts, http.MethodGet, "/readyz", "")
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, body = %s", status, body)
		}
		spec.validateResponse(t, http.MethodGet, "/readyz", status, body)
	})

	t.Run("expired run", func(t *testing.T) {
		st := memory.New()
		ts := newInstrumentedServer(t, st, nil)
		ctx := context.Background()
		base := time.Now().Add(-48 * time.Hour)
		if _, _, err := st.CreateRun(ctx, store.NewRun{
			ID: "old", TenantID: "acme", Question: "q",
			CreatedAt: base, Deadline: base.Add(time.Minute),
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, ok, err := st.Claim(ctx, "seeder"); err != nil || !ok {
			t.Fatalf("Claim: %v, %v", ok, err)
		}
		if err := st.FinishRun(ctx, "old", store.Outcome{State: run.StateSucceeded, Answer: "a", FinishedAt: base.Add(time.Hour)}); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
		if swept, err := st.Sweep(ctx, time.Now()); err != nil || swept != 1 {
			t.Fatalf("Sweep = %d, %v; want 1", swept, err)
		}
		status, body := do(t, ts, http.MethodGet, "/v1/runs/old", "")
		if status != http.StatusGone {
			t.Fatalf("status = %d, body = %s", status, body)
		}
		spec.validateResponse(t, http.MethodGet, "/v1/runs/{id}", status, body)
	})

	t.Run("cancel accepted", func(t *testing.T) {
		block := make(chan struct{})
		defer close(block)
		runner := &scriptedRunner{block: block, started: make(chan struct{}, 1)}
		ts, _ := newServer(t, runner, fakeAuth{principal: run.Principal{TenantID: "acme"}})
		_, body := do(t, ts, http.MethodPost, "/v1/runs", `{"input":"q"}`)
		id := decodeRun(t, body)["id"].(string)
		select {
		case <-runner.started:
		case <-time.After(2 * time.Second):
			t.Fatal("run did not start")
		}
		status, body := do(t, ts, http.MethodPost, "/v1/runs/"+id+"/cancel", "")
		if status != http.StatusAccepted {
			t.Fatalf("status = %d, body = %s", status, body)
		}
		spec.validateResponse(t, http.MethodPost, "/v1/runs/{id}/cancel", status, body)
	})
}

func doWithHeaders(t *testing.T, ts *httptest.Server, method, path, body string, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, resp.Header, data
}
