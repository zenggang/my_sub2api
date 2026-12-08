package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const authWrappedCapacityMessage = `authentication failed (status=503): {"error":"Too many concurrent requests"}`

func authWrappedCapacityBody(t *testing.T, code string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"error": map[string]any{
		"type": "authentication_error", "code": code, "message": authWrappedCapacityMessage,
	}})
	require.NoError(t, err)
	return body
}

type authWrappedCapacityTokenInvalidator struct {
	calls int
}

func (r *authWrappedCapacityTokenInvalidator) InvalidateToken(context.Context, *Account) error {
	r.calls++
	return nil
}

func TestOpenAIAuthWrappedCapacityClassification(t *testing.T) {
	matching := string(authWrappedCapacityBody(t, ""))
	for _, tt := range []struct {
		name, body string
		want       bool
	}{
		{"observed", matching, true},
		{"plain_text", authWrappedCapacityMessage, true},
		{"revoked_token", string(authWrappedCapacityBody(t, "token_revoked")), false},
		{"invalid_api_key", string(authWrappedCapacityBody(t, "invalid_api_key")), false},
		{"genuine_auth", `{"error":{"type":"authentication_error","message":"Invalid or expired token"}}`, false},
		{"different_nested_status", strings.ReplaceAll(matching, "status=503", "status=401"), false},
		{"different_nested_error", strings.ReplaceAll(matching, "Too many concurrent requests", "Invalid token"), false},
		{"echoed_request", `{"error":{"type":"authentication_error","message":"Invalid token"},"echo":` + matching + `}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(tt.body)
			require.Equal(t, tt.want, isOpenAIAuthWrappedCapacityError("", body))
			expectedStatus := http.StatusUnauthorized
			if tt.want {
				expectedStatus = http.StatusServiceUnavailable
			}
			require.Equal(t, expectedStatus, effectiveOpenAIUpstreamErrorStatus(http.StatusUnauthorized, "", body))
		})
	}
	require.Equal(t, http.StatusForbidden, effectiveOpenAIUpstreamErrorStatus(http.StatusForbidden, "", []byte(matching)))
}

func TestOpenAIAuthWrappedCapacitySanitizationStripsRetryDelay(t *testing.T) {
	for _, nested := range []bool{false, true} {
		name := "error"
		errorPath := "error"
		payload := map[string]any{
			"type": "error",
			"error": map[string]any{
				"type": "authentication_error", "message": authWrappedCapacityMessage,
				"status": http.StatusUnauthorized, "status_code": http.StatusUnauthorized,
				"headers":     map[string]any{"Retry-After": "326", "x-request-id": "fixture-request"},
				"retry_after": 326, "retry_after_ms": 326000, "resets_at": 123, "resets_in_seconds": 326,
			},
		}
		if nested {
			name = "response_failed"
			errorPath = "response.error"
			payload = map[string]any{"type": "response.failed", "response": map[string]any{"error": payload["error"]}}
		}
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			out, changed := sanitizeOpenAICapacityShedErrorCodeForClient(body)
			require.True(t, changed)
			require.Equal(t, "server_error", gjson.GetBytes(out, errorPath+".code").String())
			require.Equal(t, "server_error", gjson.GetBytes(out, errorPath+".type").String())
			require.Equal(t, int64(http.StatusServiceUnavailable), gjson.GetBytes(out, errorPath+".status").Int())
			require.Equal(t, int64(http.StatusServiceUnavailable), gjson.GetBytes(out, errorPath+".status_code").Int())
			require.Equal(t, authWrappedCapacityMessage, gjson.GetBytes(out, errorPath+".message").String())
			require.Equal(t, "fixture-request", gjson.GetBytes(out, errorPath+".headers.x-request-id").String())
			for _, field := range []string{"headers.Retry-After", "retry_after", "retry_after_ms", "resets_at", "resets_in_seconds"} {
				require.False(t, gjson.GetBytes(out, errorPath+"."+field).Exists(), field)
			}
		})
	}
}

func TestOpenAIAuthWrappedCapacityPreservesSchedulingAndToken(t *testing.T) {
	for _, gatewayPath := range []bool{false, true} {
		name := "rate_limit"
		if gatewayPath {
			name = "gateway"
		}
		t.Run(name, func(t *testing.T) {
			repo := &openAIAuthPolicyAccountRepo{}
			invalidator := &authWrappedCapacityTokenInvalidator{}
			limits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
			limits.tokenCacheInvalidator = invalidator
			gateway := &OpenAIGatewayService{rateLimitService: limits}
			limits.SetAccountRuntimeBlocker(gateway)
			account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
				Credentials: map[string]any{"refresh_token": "fixture-refresh"}}
			body := authWrappedCapacityBody(t, "")
			var disabled bool
			if gatewayPath {
				disabled = gateway.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusUnauthorized, nil, body, "gpt-6.1-sol")
			} else {
				disabled = limits.HandleUpstreamError(context.Background(), account, http.StatusUnauthorized, nil, body, "gpt-6.1-sol")
			}
			require.False(t, disabled)
			require.Zero(t, repo.tempCalls)
			require.Zero(t, repo.setErrorCalls)
			require.Zero(t, invalidator.calls)
			require.True(t, account.IsSchedulable())
			require.False(t, gateway.isOpenAIAccountRuntimeBlocked(account))
		})
	}
}

func TestOpenAIAuthWrappedCapacityHTTPUses503RetryPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := authWrappedCapacityBody(t, "")
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	headers := http.Header{"Retry-After": {"1"}}
	require.True(t, (&OpenAIGatewayService{}).shouldFailoverOpenAIUpstreamResponse(account, http.StatusUnauthorized, "", body))
	require.True(t, shouldFailoverOpenAIPassthroughResponse(account, http.StatusUnauthorized, body))
	for _, passthrough := range []bool{false, true} {
		name := "native"
		if passthrough {
			name = "passthrough"
		}
		t.Run(name, func(t *testing.T) {
			svc := &OpenAIGatewayService{}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			var failure *UpstreamFailoverError
			if passthrough {
				err := svc.handleFailoverErrorResponsePassthrough(context.Background(), &http.Response{StatusCode: http.StatusUnauthorized, Header: headers},
					c, account, []byte(`{"model":"gpt-6.1-sol"}`), body)
				require.ErrorAs(t, err, &failure)
			} else {
				failure = svc.newOpenAIAccountFailoverError(account, http.StatusUnauthorized, headers, body, authWrappedCapacityMessage, false, false)
			}
			require.Equal(t, http.StatusServiceUnavailable, failure.StatusCode)
			require.Equal(t, http.StatusServiceUnavailable, failure.ClientStatusCode)
			require.True(t, failure.RetryableOnSameAccount)
			require.True(t, failure.RequestScopedTransient)
			require.True(t, failure.IsOpenAICapacityShed())
			require.False(t, failure.IsCredentialFailure())
			require.Equal(t, time.Second, failure.SameAccountRetryDelay)
			require.Equal(t, body, failure.ResponseBody, "keep original provider detail for diagnosis")
			repo := &capacityShedAccountRepoStub{}
			(&GatewayService{accountRepo: repo}).TempUnscheduleRetryableError(context.Background(), account.ID, failure)
			require.Zero(t, repo.tempUnschedCalls, "retry exhaustion must not pause the account")
		})
	}
}

func TestOpenAIAuthWrappedCapacityStreamBeforeAndAfterOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var upstreamError map[string]any
	require.NoError(t, json.Unmarshal(authWrappedCapacityBody(t, ""), &upstreamError))
	payload, err := json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{
		"id": "resp_fixture", "status": "failed", "error": upstreamError["error"],
	}})
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, openAIStreamFailureStatus(payload, authWrappedCapacityMessage))
	require.False(t, openAIStreamCredentialAuthFailure(payload))
	for _, passthrough := range []bool{false, true} {
		for _, outputStarted := range []bool{false, true} {
			name := "native"
			if passthrough {
				name = "passthrough"
			}
			if outputStarted {
				name += "/after_output"
			} else {
				name += "/before_output"
			}
			t.Run(name, func(t *testing.T) {
				repo := &openAIAuthPolicyAccountRepo{}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil)}
				account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				stream := ""
				if outputStarted {
					stream = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"already emitted\"}\n\n"
				}
				stream += "data: " + string(payload) + "\n\n"
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}
				var forwardErr error
				if passthrough {
					_, forwardErr = svc.handleStreamingResponsePassthrough(context.Background(), resp, c, account, time.Now(), "gpt-6.1-sol", "gpt-6.1-sol")
				} else {
					_, forwardErr = svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-6.1-sol", "gpt-6.1-sol")
				}
				require.Zero(t, repo.tempCalls)
				require.Zero(t, repo.setErrorCalls)
				var failure *UpstreamFailoverError
				if outputStarted {
					require.False(t, errors.As(forwardErr, &failure), "never replay after semantic output")
					require.Contains(t, rec.Body.String(), "already emitted")
					require.Contains(t, rec.Body.String(), `"type":"server_error"`)
					require.Contains(t, rec.Body.String(), `"code":"server_error"`)
				} else {
					require.ErrorAs(t, forwardErr, &failure)
					require.Equal(t, 503, failure.StatusCode)
					require.True(t, failure.RequestScopedTransient)
					require.Empty(t, rec.Body.String())
				}
			})
		}
	}
	updated, changed := sanitizeOpenAICapacityShedErrorCodeForClient([]byte(`{"type":"error","error":{"type":"authentication_error","status":401,"message":` + string(mustMarshalAuthWrappedCapacityMessage(t)) + `}}`))
	require.True(t, changed)
	require.Equal(t, int64(503), gjson.GetBytes(updated, "error.status").Int())
}

func mustMarshalAuthWrappedCapacityMessage(t *testing.T) []byte {
	t.Helper()
	data, err := json.Marshal(authWrappedCapacityMessage)
	require.NoError(t, err)
	return data
}
