package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/gin-gonic/gin"
)

func TestProtectedAPI(t *testing.T) {
	const sample = "dev-api-key-please-change-in-production"
	r := gin.New()
	r.Use(CORS(), RateLimit(3), Auth(&config.SecurityConfig{APIKeys: []config.APIKey{{Key: sample}, {Key: "private"}}}))
	r.GET("/v1/jobs", func(c *gin.Context) { c.Status(http.StatusOK) })
	for _, tc := range []struct {
		method, path, key string
		want              int
	}{
		{http.MethodOptions, "/v1/jobs", "", http.StatusNoContent},
		{http.MethodGet, "/v1/jobs?api_key=private", "", http.StatusUnauthorized},
		{http.MethodGet, "/v1/jobs", sample, http.StatusForbidden},
		{http.MethodGet, "/v1/jobs", "private", http.StatusOK},
		{http.MethodGet, "/v1/jobs", "private", http.StatusTooManyRequests},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("X-API-Key", tc.key)
		res := httptest.NewRecorder()
		r.ServeHTTP(res, req)
		if res.Code != tc.want || res.Header().Get("Access-Control-Allow-Credentials") != "" ||
			(tc.want == http.StatusTooManyRequests && res.Header().Get("Retry-After") == "") {
			t.Fatalf("%s %s returned %d with headers %v", tc.method, tc.path, res.Code, res.Header())
		}
	}
}
