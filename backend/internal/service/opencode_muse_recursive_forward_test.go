//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMuseRecursiveToolSchemaForwardScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name, model, platform, protocol string
		wantChanged                     bool
	}{
		{"mapped chat", "alias-muse", PlatformOpenCodeGo, APIProtocolChatCompletions, true},
		{"native responses", "alias-muse", PlatformOpenCodeGo, APIProtocolResponses, true},
		{"other model", "other-model", PlatformOpenCodeGo, APIProtocolChatCompletions, false},
		{"other provider", "alias-muse", PlatformOpenAI, APIProtocolChatCompletions, false},
	}
	deepSchema, err := json.Marshal(museNestedObjectSchema(12, map[string]any{"type": "string"}))
	require.NoError(t, err)
	for _, tt := range tests {
		for _, parameters := range []string{museRecursiveParams, string(deepSchema)} {
			t.Run(tt.name, func(t *testing.T) {
				account := openCodeMappedTestAccount()
				account.Platform = tt.platform
				account.Credentials["model_mapping"] = map[string]any{"alias-muse": "muse-ember-1.1-free", "other-model": "other-model"}
				account.Credentials["protocol_rules"] = []any{map[string]any{"pattern": "*", "protocol": tt.protocol}}
				responseBody := deepSeekChatFallbackOKBody
				if tt.protocol == APIProtocolResponses {
					responseBody = `{"id":"resp_mock","object":"response","model":"muse-ember-1.1-free","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
				}
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(responseBody))}}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
				body := []byte(`{"model":"` + tt.model + `","stream":false,"input":"hi","tools":[{"type":"function","name":"tree","parameters":` + parameters + `}]}`)
				c, _ := codexHTTPRuntimeContext(body)
				_, err := svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				var schema gjson.Result
				if strings.Contains(upstream.lastReq.URL.Path, "chat/completions") {
					schema = gjson.GetBytes(upstream.lastBody, "tools.0.function.parameters")
				} else {
					schema = gjson.GetBytes(upstream.lastBody, "tools.0.parameters")
				}
				require.True(t, schema.Exists(), "upstream=%s", upstream.lastBody)
				if tt.wantChanged {
					require.NotContains(t, schema.Raw, `"$ref"`)
					var parsed any
					require.NoError(t, json.Unmarshal([]byte(schema.Raw), &parsed))
					require.LessOrEqual(t, museJSONContainerDepth(parsed), museToolSchemaDepthLimit)
				} else {
					require.JSONEq(t, parameters, schema.Raw)
				}
			})
		}
	}
}
