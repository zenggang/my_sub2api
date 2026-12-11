//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type museLiveHTTP struct{ client *http.Client }

func (u *museLiveHTTP) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.client.Do(req)
}
func (u *museLiveHTTP) DoWithTLS(req *http.Request, p string, id int64, n int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, p, id, n)
}

// 显式提供测试账号时才调用真实上游；默认测试不会发起网络请求。
func TestMuseRecursiveLiveToolRoundTrip(t *testing.T) {
	key := os.Getenv("SUB2API_MUSE_LIVE_API_KEY")
	if key == "" {
		t.Skip("set SUB2API_MUSE_LIVE_API_KEY to run the OpenCode integration test")
	}
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
			account := codexHTTPRuntimeAccount(PlatformOpenCodeGo, true)
			account.Credentials["api_key"] = key
			account.Credentials["base_url"] = DefaultOpenCodeGoBaseURL
			account.Credentials["model_mapping"] = map[string]any{"muse-ember-1.1-free": "muse-ember-1.1-free"}
			account.Credentials["protocol_rules"] = []any{map[string]any{"pattern": "*", "protocol": APIProtocolChatCompletions}}
			svc := &OpenAIGatewayService{cfg: deepSeekChatFallbackTestConfig(), httpUpstream: &museLiveHTTP{client: &http.Client{Timeout: 45 * time.Second}}}
			var root map[string]any
			require.NoError(t, json.Unmarshal([]byte(`{"model":"muse-ember-1.1-free","input":"Use test_node for a node named root with one child named leaf. You must use the tool.","max_output_tokens":1024,"tools":[{"type":"function","name":"test_node","description":"Process a node tree.","parameters":`+museRecursiveParams+`} ]}`), &root))
			root["stream"] = stream
			body, err := json.Marshal(root)
			require.NoError(t, err)
			c, rec := codexHTTPRuntimeContext(body)
			_, err = svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err, "gateway status=%d", rec.Code)
			complete := codexHTTPRuntimeCompleted(t, rec.Body.String(), stream)
			call := complete.Get(`output.#(type=="function_call")`)
			require.True(t, call.Exists(), "no function call returned")
			require.Equal(t, "test_node", call.Get("name").String())
			require.True(t, gjson.Valid(call.Get("arguments").String()))
			var callItem map[string]any
			require.NoError(t, json.Unmarshal([]byte(call.Raw), &callItem))
			root["stream"] = false
			root["input"] = []any{
				map[string]any{"role": "user", "content": "Use test_node for root with child leaf."},
				callItem,
				map[string]any{"type": "function_call_output", "call_id": call.Get("call_id").String(), "output": "tree accepted"},
			}
			follow, err := json.Marshal(root)
			require.NoError(t, err)
			c2, rec2 := codexHTTPRuntimeContext(follow)
			_, err = svc.Forward(context.Background(), c2, account, follow)
			require.NoError(t, err)
			require.Equal(t, "completed", gjson.Get(rec2.Body.String(), "status").String())
		})
	}
}
