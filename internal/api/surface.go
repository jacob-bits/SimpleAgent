package api

import "net/http"

// apiOperation is one HTTP endpoint. The same table drives chi registration
// and the generated OpenAPI document; Bind is the only runtime-only field.
type apiOperation struct {
	ID      string
	Method  string
	Group   string
	Path    string
	Auth    bool
	Timeout bool
	SSE     bool

	Bind func(*Server) http.HandlerFunc

	Summary   string
	Tag       string
	Params    []apiParameter
	Request   *apiRequestBody
	Responses []apiResponse
}

// apiParameter describes a path, query or header parameter.
type apiParameter struct {
	In          string
	Name        string
	Required    bool
	Description string
	Schema      apiSchema
}

// apiRequestBody describes the JSON body accepted by an operation.
type apiRequestBody struct {
	Schema   string
	Required bool
}

// apiSchema is the small schema model the generator understands. Ref points
// at a component schema; OneOf lists component schemas; Type is used for the
// scalar bodies of the SSE and metrics endpoints.
type apiSchema struct {
	Ref       string
	OneOf     []string
	Type      string
	Format    string
	Minimum   *int
	Maximum   *int
	Default   *int
	MaxLength *int
}

// apiResponse describes one status code of an operation.
type apiResponse struct {
	Status      int
	Description string
	Schema      apiSchema
	ContentType string
	Headers     []string
}

func refSchema(name string) apiSchema {
	return apiSchema{Ref: name}
}

func scalarSchema(typ string) apiSchema {
	return apiSchema{Type: typ}
}

func intPtr(v int) *int {
	return &v
}

func errorResponse(status int) apiResponse {
	return apiResponse{
		Status:      status,
		Description: http.StatusText(status),
		Schema:      refSchema("ErrorResponse"),
	}
}

func runIDParameter() apiParameter {
	return apiParameter{
		In:          "path",
		Name:        "id",
		Required:    true,
		Description: "run identifier",
		Schema:      scalarSchema("string"),
	}
}

// apiOperations is the single source for routes and the OpenAPI surface.
// Keep responses in sync with the handlers; the contract tests exercise them.
var apiOperations = []apiOperation{
	{
		ID:      "createRun",
		Method:  http.MethodPost,
		Group:   "/v1",
		Path:    "/runs",
		Auth:    true,
		Timeout: true,
		Bind:    func(s *Server) http.HandlerFunc { return s.handleCreateRun },
		Summary: "Create an asynchronous run",
		Tag:     "runs",
		Params: []apiParameter{
			{
				In:          "header",
				Name:        "Idempotency-Key",
				Description: "optional client key; repeated requests with the same key are deduplicated",
				Schema:      apiSchema{Type: "string", MaxLength: intPtr(maxIdempotencyKeyBytes)},
			},
		},
		Request: &apiRequestBody{Schema: "CreateRunRequest", Required: true},
		Responses: []apiResponse{
			{
				Status:      http.StatusAccepted,
				Description: "run accepted",
				Schema:      refSchema("Run"),
				Headers:     []string{"Idempotent-Replayed"},
			},
			{
				Status:      http.StatusOK,
				Description: "replayed idempotent request",
				Schema:      refSchema("Run"),
				Headers:     []string{"Idempotent-Replayed"},
			},
			errorResponse(http.StatusBadRequest),
			errorResponse(http.StatusUnauthorized),
			errorResponse(http.StatusForbidden),
			errorResponse(http.StatusRequestEntityTooLarge),
			errorResponse(http.StatusUnprocessableEntity),
			errorResponse(http.StatusTooManyRequests),
			errorResponse(http.StatusInternalServerError),
			errorResponse(http.StatusServiceUnavailable),
		},
	},
	{
		ID:      "listRuns",
		Method:  http.MethodGet,
		Group:   "/v1",
		Path:    "/runs",
		Auth:    true,
		Timeout: true,
		Bind:    func(s *Server) http.HandlerFunc { return s.handleListRuns },
		Summary: "List runs visible to the caller",
		Tag:     "runs",
		Params: []apiParameter{
			{
				In:          "query",
				Name:        "limit",
				Description: "maximum number of items; values above 200 are clamped",
				Schema:      apiSchema{Type: "integer", Minimum: intPtr(1), Default: intPtr(defaultListLimit)},
			},
			{
				In:          "query",
				Name:        "cursor",
				Description: "opaque cursor from a previous response",
				Schema:      scalarSchema("string"),
			},
		},
		Responses: []apiResponse{
			{Status: http.StatusOK, Description: "runs", Schema: refSchema("RunList")},
			errorResponse(http.StatusBadRequest),
			errorResponse(http.StatusUnauthorized),
			errorResponse(http.StatusInternalServerError),
		},
	},
	{
		ID:      "getRun",
		Method:  http.MethodGet,
		Group:   "/v1",
		Path:    "/runs/{id}",
		Auth:    true,
		Timeout: true,
		Bind:    func(s *Server) http.HandlerFunc { return s.handleGetRun },
		Summary: "Get one run",
		Tag:     "runs",
		Params:  []apiParameter{runIDParameter()},
		Responses: []apiResponse{
			{Status: http.StatusOK, Description: "run", Schema: refSchema("Run")},
			errorResponse(http.StatusUnauthorized),
			errorResponse(http.StatusNotFound),
			errorResponse(http.StatusGone),
			errorResponse(http.StatusInternalServerError),
		},
	},
	{
		ID:      "cancelRun",
		Method:  http.MethodPost,
		Group:   "/v1",
		Path:    "/runs/{id}/cancel",
		Auth:    true,
		Timeout: true,
		Bind:    func(s *Server) http.HandlerFunc { return s.handleCancel },
		Summary: "Cancel a queued or running run",
		Tag:     "runs",
		Params:  []apiParameter{runIDParameter()},
		Responses: []apiResponse{
			{
				Status:      http.StatusAccepted,
				Description: "cancellation accepted",
				Schema:      apiSchema{OneOf: []string{"Run", "Status"}},
			},
			errorResponse(http.StatusUnauthorized),
			errorResponse(http.StatusNotFound),
			errorResponse(http.StatusConflict),
			errorResponse(http.StatusInternalServerError),
			errorResponse(http.StatusServiceUnavailable),
		},
	},
	{
		ID:      "streamRunEvents",
		Method:  http.MethodGet,
		Group:   "/v1",
		Path:    "/runs/{id}/events",
		Auth:    true,
		Timeout: false,
		SSE:     true,
		Bind:    func(s *Server) http.HandlerFunc { return s.handleEvents },
		Summary: "Stream run events over SSE",
		Tag:     "runs",
		Params: []apiParameter{
			runIDParameter(),
			{
				In:          "header",
				Name:        "Last-Event-ID",
				Description: "replay events after this sequence number; invalid values start from the beginning",
				Schema:      apiSchema{Type: "integer", Format: "int64"},
			},
		},
		Responses: []apiResponse{
			{
				Status:      http.StatusOK,
				Description: "server-sent event stream",
				Schema:      scalarSchema("string"),
				ContentType: "text/event-stream",
			},
			errorResponse(http.StatusUnauthorized),
			errorResponse(http.StatusNotFound),
			errorResponse(http.StatusInternalServerError),
		},
	},
	{
		ID:      "healthz",
		Method:  http.MethodGet,
		Path:    "/healthz",
		Timeout: false,
		Bind:    func(s *Server) http.HandlerFunc { return s.handleHealthz },
		Summary: "Liveness probe",
		Tag:     "health",
		Responses: []apiResponse{
			{Status: http.StatusOK, Description: "process is alive", Schema: refSchema("Status")},
		},
	},
	{
		ID:      "readyz",
		Method:  http.MethodGet,
		Path:    "/readyz",
		Timeout: false,
		Bind:    func(s *Server) http.HandlerFunc { return s.handleReadyz },
		Summary: "Readiness probe",
		Tag:     "health",
		Responses: []apiResponse{
			{Status: http.StatusOK, Description: "ready to serve", Schema: refSchema("Status")},
			{Status: http.StatusServiceUnavailable, Description: "draining or store unavailable", Schema: refSchema("Status")},
		},
	},
	{
		ID:      "metrics",
		Method:  http.MethodGet,
		Path:    "/metrics",
		Timeout: false,
		Bind: func(s *Server) http.HandlerFunc {
			if s.deps.Metrics == nil {
				return nil
			}
			return s.deps.Metrics.Handler().ServeHTTP
		},
		Summary: "Prometheus metrics",
		Tag:     "metrics",
		Responses: []apiResponse{
			{
				Status:      http.StatusOK,
				Description: "Prometheus text exposition",
				Schema:      scalarSchema("string"),
				ContentType: "text/plain",
			},
		},
	},
}
