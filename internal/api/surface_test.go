package api

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"simpleagent/internal/metrics"
)

func TestSurfaceMatchesRouter(t *testing.T) {
	tests := []struct {
		name    string
		metrics *metrics.Metrics
		want    func(string) bool
	}{
		{
			name:    "metrics enabled",
			metrics: metrics.New(),
			want:    func(string) bool { return true },
		},
		{
			name: "metrics disabled",
			want: func(route string) bool {
				return !strings.HasSuffix(route, " /metrics")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{deps: Deps{Metrics: tt.metrics}}
			got := walkRoutes(t, s.routes())
			want := make([]string, 0, len(apiOperations))
			for _, op := range apiOperations {
				if !tt.want(op.Method + " " + op.Group + op.Path) {
					continue
				}
				want = append(want, op.Method+" "+op.Group+op.Path)
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("router routes = %v, want %v", got, want)
			}
		})
	}
}

func walkRoutes(t *testing.T, handler http.Handler) []string {
	t.Helper()
	routes, ok := handler.(chi.Routes)
	if !ok {
		t.Fatalf("router is %T, want chi.Routes", handler)
	}
	var got []string
	err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// chi reports the /v1 group as a mount; the concrete routes below it
		// are what the surface table declares.
		if strings.HasSuffix(route, "/*") {
			return nil
		}
		got = append(got, method+" "+route)
		return nil
	})
	if err != nil {
		t.Fatalf("walk routes: %v", err)
	}
	return got
}
