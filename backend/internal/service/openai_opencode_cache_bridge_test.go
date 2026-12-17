//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenCodeGoCacheBridge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "deepseek-v4.1-flash"
	const alias = "deepseek-flash"

	// Use the same upstream usage in both response formats so that adding the
	// observation to the final result cannot silently replace accounting data.
	response := func(stream bool) *http.Response {
		const usage = `"usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":6}}`
		contentType := "application/json"
		raw := `{"id":"chatcmpl_test","object":"chat.completion","model":"` + model + `","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],` + usage + `}`
		if stream {
			contentType = "text/event-stream"
			const chunk = `data: {"id":"chatcmpl_test","object":"chat.completion.chunk","model":"` + model + `",`
			raw = chunk + `"choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}` + "\n\n" +
				chunk + `"choices":[],` + usage + "}\n\ndata: [DONE]\n\n"
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       io.NopCloser(strings.NewReader(raw)),
		}
	}

	tests := []struct {
		path, first, next, hint string
	}{
		{
			path:  "/v1/chat/completions",
			first: `"messages":[{"role":"system","content":"workspace A"},{"role":"user","content":[{"type":"text","text":"read order"}]}]`,
			next:  `"messages":[{"role":"system","content":"workspace A"},{"role":"user","content":[{"type":"text","text":"read order"}]},{"role":"assistant","content":"OK"},{"role":"user","content":[{"type":"text","text":"next"}]}]`,
			hint:  `"prompt_cache_key":"body-session"`,
		},
		{
			// DSH moves the ephemeral marker to the newest user message and
			// can replay the previous text block as a plain string.
			path:  "/v1/messages",
			first: `"max_tokens":128000,"system":[{"type":"text","text":"workspace A","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"read order","cache_control":{"type":"ephemeral"}}]}]`,
			next:  `"max_tokens":128000,"system":[{"type":"text","text":"workspace A","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"read order"},{"role":"assistant","content":[{"type":"text","text":"OK"}]},{"role":"user","content":[{"type":"text","text":"next","cache_control":{"type":"ephemeral"}}]}]`,
			hint:  `"metadata":{"user_id":"body-session"}`,
		},
		{
			path:  "/v1/responses",
			first: `"instructions":"workspace A","input":[{"role":"user","content":"read order"}]`,
			next:  `"instructions":"workspace A","input":[{"role":"user","content":"read order"},{"role":"assistant","content":"OK"},{"role":"user","content":"next"}]`,
			hint:  `"prompt_cache_key":"body-session"`,
		},
	}

	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", strings.TrimPrefix(tc.path, "/v1/"), stream), func(t *testing.T) {
				type sent struct {
					id   string
					body string
					obs  *openCodeCacheObservation
				}
				forward := func(mode string, percent int, requestedModel, fields, header string) sent {
					t.Helper()
					body := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,%s}`, requestedModel, stream, fields))
					c := adaptiveProtocolTestContext(tc.path, body)
					c.Set("api_key", &APIKey{ID: 17})
					if header != "" {
						c.Request.Header.Set(openCodeSessionHeader, header)
					}
					account := forceChatMessagesFallbackAccount()
					account.Platform = PlatformOpenCodeGo
					account.Credentials["account_mode"] = AccountModeGo
					account.Credentials["api_protocol"] = APIProtocolChatCompletions
					account.Credentials["base_url"] = DefaultOpenCodeGoBaseURL
					account.Credentials["model_mapping"] = map[string]any{alias: model, model: model}

					repo := &settingRepoStub{values: map[string]string{
						SettingKeyOpenCodeGoCache: fmt.Sprintf(`{"mode":%q,"rollout_percent":%d}`, mode, percent),
					}}
					cfg := rawChatCompletionsTestConfig()
					upstream := &httpUpstreamRecorder{resp: response(stream)}
					svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, settingService: NewSettingService(repo, cfg)}
					ctx := context.Background()
					var result *OpenAIForwardResult
					var err error
					switch tc.path {
					case "/v1/chat/completions":
						result, err = svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
					case "/v1/messages":
						result, err = svc.ForwardAsAnthropic(ctx, c, account, body, "", "")
					case "/v1/responses":
						result, err = svc.Forward(ctx, c, account, body)
					}
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Equal(t, 9, result.Usage.InputTokens)
					require.Equal(t, 6, result.Usage.CacheReadInputTokens)
					require.Equal(t, 2, result.Usage.OutputTokens)
					require.Len(t, upstream.requests, 1)
					require.Equal(t, DefaultOpenCodeGoBaseURL+"/chat/completions", upstream.lastReq.URL.String())
					require.Equal(t, model, gjson.GetBytes(upstream.lastBody, "model").String())
					id := upstream.lastReq.Header.Get(openCodeSessionHeader)
					require.NotEmpty(t, id)
					requireSingleOpenCodeSessionHeader(t, upstream.lastReq.Header, id)
					require.Equal(t, header, c.Request.Header.Get(openCodeSessionHeader))
					if mode == "off" {
						require.Nil(t, result.openCodeCache)
					} else {
						obs := result.openCodeCache
						require.NotNil(t, obs)
						require.Equal(t, mode, obs.Mode)
						require.NotEmpty(t, obs.Source)
						require.NotEmpty(t, obs.Actual)
						require.NotEqual(t, id, obs.Actual)
					}
					return sent{id, string(upstream.lastBody), result.openCodeCache}
				}

				off := forward("off", 0, alias, tc.first, "")
				offAgain := forward("off", 0, alias, tc.first, "")
				require.NotEqual(t, off.id, offAgain.id)

				first := forward("active", 100, alias, tc.first, "")
				next := forward("active", 100, model, tc.next, "")
				_, err := uuid.Parse(first.id)
				require.NoError(t, err)
				require.Equal(t, "treatment", first.obs.Arm)
				require.Equal(t, first.id, next.id)
				require.NotEmpty(t, first.obs.Candidate)
				require.NotEmpty(t, first.obs.Anchor)
				require.Equal(t, first.obs.Candidate, next.obs.Candidate)
				require.Equal(t, first.obs.Anchor, next.obs.Anchor)
				require.Equal(t, first.obs.Actual, next.obs.Actual)
				require.JSONEq(t, off.body, first.body)

				for _, trial := range []struct {
					mode, arm string
				}{{"shadow", "shadow"}, {"active", "control"}} {
					a := forward(trial.mode, 0, alias, tc.first, "")
					b := forward(trial.mode, 0, model, tc.next, "")
					require.Equal(t, trial.arm, a.obs.Arm)
					require.NotEqual(t, a.id, b.id)
					require.NotEqual(t, a.obs.Actual, b.obs.Actual)
					require.Equal(t, first.obs.Candidate, a.obs.Candidate)
					require.Equal(t, first.obs.Candidate, b.obs.Candidate)
					require.JSONEq(t, off.body, a.body)
				}

				withHint := tc.first + "," + tc.hint
				bodyHint := forward("active", 100, alias, withHint, "")
				require.Equal(t, "body-session", bodyHint.id)
				require.Equal(t, "existing", bodyHint.obs.Arm)
				native := forward("active", 100, alias, withHint, "native-session")
				require.Equal(t, "native-session", native.id)
				require.Equal(t, "existing", native.obs.Arm)
				require.JSONEq(t, bodyHint.body, native.body)
			})
		}
	}
}
