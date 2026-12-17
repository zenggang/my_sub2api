package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenCodeGoCacheAdminSettings(t *testing.T) {
	repo := newTestSettingRepo()
	svc := service.NewSettingService(repo, &config.Config{})
	h := NewSettingHandler(svc, nil, nil, nil, nil, nil, nil)
	const path = "/api/v1/admin/settings/opencode-go-cache"
	r := gin.New()
	r.GET(path, h.GetOpenCodeGoCacheSettings)
	r.PUT(path, h.UpdateOpenCodeGoCacheSettings)
	request := func(method, body string, status int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		require.Equal(t, status, rec.Code, rec.Body.String())
		var result struct {
			Data json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		return string(result.Data)
	}

	require.JSONEq(t, `{"mode":"off","rollout_percent":0}`, request(http.MethodGet, "", http.StatusOK))
	for _, body := range []string{
		`{"mode":"shadow","rollout_percent":0}`,
		`{"mode":"active","rollout_percent":0}`,
		`{"mode":"active","rollout_percent":100}`,
		`{"mode":"off","rollout_percent":0}`,
	} {
		require.JSONEq(t, body, request(http.MethodPut, body, http.StatusOK))
		require.JSONEq(t, body, repo.values["opencode_go_cache"])
		require.JSONEq(t, body, request(http.MethodGet, "", http.StatusOK))
	}
	last := repo.values["opencode_go_cache"]
	for _, body := range []string{
		`{"mode":"test"}`, `{"mode":"active","rollout_percent":-1}`,
		`{"mode":"active","rollout_percent":101}`, `{"mode":"active","rollout_percent":20.5}`,
	} {
		request(http.MethodPut, body, http.StatusBadRequest)
		require.Equal(t, last, repo.values["opencode_go_cache"])
	}
}
