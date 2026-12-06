package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/gin-gonic/gin"
)

type settingsStub struct {
	patches []config.SettingsPatch
	err     error
}

func (s *settingsStub) Get(context.Context) (config.SettingsView, error) {
	return config.SettingsView{}, s.err
}

func (s *settingsStub) Update(_ context.Context, patch config.SettingsPatch) (config.SettingsView, error) {
	s.patches = append(s.patches, patch)
	return config.SettingsView{}, s.err
}

func TestSettingsPatchOnlyAcceptsEditableFields(t *testing.T) {
	store := &settingsStub{}
	router := gin.New()
	router.PATCH("/v1/settings", NewSettingsHandler(store).Update)
	for _, body := range []string{
		`{"navidrome_password_set":true}`, `{"api_key":"unauthorized-field"}`,
		`{"restart_required":false}`, `{"netease_enhanced_base_url":"http://other.internal"}`, `null`, `{} {}`,
	} {
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, httptest.NewRequest(http.MethodPatch, "/v1/settings", strings.NewReader(body)))
		if reply.Code != http.StatusBadRequest {
			t.Fatalf("PATCH %s: got %d, want 400", body, reply.Code)
		}
	}
	if len(store.patches) != 0 {
		t.Fatalf("store received invalid patches: %d", len(store.patches))
	}

	reply := httptest.NewRecorder()
	router.ServeHTTP(reply, httptest.NewRequest(http.MethodPatch, "/v1/settings",
		strings.NewReader(`{"navidrome_password":"new-secret"}`)))
	if reply.Code != http.StatusOK || len(store.patches) != 1 {
		t.Fatalf("valid patch: got %d, applied %d times", reply.Code, len(store.patches))
	}
	if password := store.patches[0].NavidromePassword; password == nil || *password != "new-secret" {
		t.Fatal("replacement password was not passed to the settings store")
	}
	if strings.Contains(reply.Body.String(), "new-secret") || reply.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected settings response: %s", reply.Body.String())
	}
}

func TestSettingsStorageErrorsStayPrivate(t *testing.T) {
	h := NewSettingsHandler(&settingsStub{err: errors.New("storage error with credentials")})
	router := gin.New()
	router.GET("/v1/settings", h.Get)
	router.PATCH("/v1/settings", h.Update)
	for _, method := range []string{http.MethodGet, http.MethodPatch} {
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, httptest.NewRequest(method, "/v1/settings", strings.NewReader("{}")))
		if reply.Code != http.StatusInternalServerError || strings.Contains(reply.Body.String(), "credentials") {
			t.Errorf("%s: unexpected status %d, body %s", method, reply.Code, reply.Body.String())
		}
	}
}
