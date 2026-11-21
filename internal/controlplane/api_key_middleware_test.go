package controlplane

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAPIKeyMiddlewareCallsNextOnce(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		path   string
		header string
		calls  int
	}{
		{name: "health is open", path: "/healthz", calls: 1},
		{name: "no key stops the request", path: "/v1/sandboxes", calls: 0},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodGet, c.path, http.NoBody)
			if c.header != "" {
				req.Header.Set("Authorization", c.header)
			}

			calls := 0
			next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ })
			apiKeyMiddleware("a-key", next).ServeHTTP(httptest.NewRecorder(), req)

			if calls != c.calls {
				t.Fatalf("next called %d times, want %d", calls, c.calls)
			}
		})
	}
}
