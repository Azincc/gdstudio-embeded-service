package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRecoveryAndAccessLogUseConfiguredLogger(t *testing.T) {
	core, records := observer.New(zap.InfoLevel)
	log := zap.New(core)
	router := gin.New()
	router.Use(RequestLogger(log), Recovery(log))
	router.GET("/request", func(*gin.Context) { panic("request failed") })
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/request?api_key=private", nil))

	if response.Code != http.StatusInternalServerError {
		t.Fatalf("got HTTP %d", response.Code)
	}
	logs := records.All()
	if len(logs) != 2 {
		t.Fatalf("expected a recovery and an access log, got %d", len(logs))
	}
	panicFields, access := logs[0].ContextMap(), logs[1].ContextMap()
	stack, _ := panicFields["stack"].(string)
	if stack == "" || panicFields["path"] != "/request" || access["path"] != "/request" ||
		access["status"] != int64(http.StatusInternalServerError) {
		t.Fatalf("missing stack, request path, or response status: %v, %v", panicFields, access)
	}
}
