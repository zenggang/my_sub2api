//go:build unit

package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type responsesMeteringSink struct {
	service.TaskMeteringRepository
	records []service.TaskMeteringRequest
}

func (s *responsesMeteringSink) Record(_ context.Context, record service.TaskMeteringRequest) error {
	s.records = append(s.records, record)
	return nil
}

func TestTaskMeteringResponsesStreamRejection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "task-metering-tests-only-0123456789"
	const failed = "data: " + `{"type":"response.failed","response":{"id":"resp_blocked","status":"failed","error":{"code":"cyber_policy","message":"rejected"},"usage":{"input_tokens":1200,"output_tokens":300}}}` + "\n\n"
	now := time.Now().Unix()
	message := fmt.Sprintf("v1.%d.11.%s.1.ebc86a63-c626-4120-88e3-4823af83f3a2.9e8d7a43-1f6b-45a2-afe5-d5f93a6d1c4c.primary.main.%d", now, strings.Repeat("b", 64), now*1000)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(message))
	signed := fmt.Sprintf("%s.%x", message, mac.Sum(nil))

	for _, tc := range []struct {
		name, header, auditID string
		keyID                 int64
		trusted               bool
	}{
		{"signed", signed, "req-audit", 11, true},
		{"signed with reserved audit prefix", signed, "web_search:audit", 11, true},
		{"unsigned", "", "req-audit", 11, false},
		{"wrong key", signed, "req-audit", 12, false},
		{"invalid signature", signed + "0", "req-audit", 11, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Default.RateMultiplier = 1
			accounts := openAIImagesFailoverAccountRepo{accounts: []service.Account{{
				ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "test"},
			}}}
			upstream := &compositePoolFakeUpstream{respond: func(compositePoolUpstreamCall, int) *http.Response {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(failed))}
			}}
			usage := &compositePoolUsageLogRepo{}
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gw := service.NewOpenAIGatewayService(accounts, usage, nil, nil, nil, nil, nil, cfg, nil, nil,
				service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			gw.SetAccountUserPauseService(newUnpausedAccountUserPauseService())
			audit := &contentModerationHandlerTestRepo{}
			moderation := service.NewContentModerationService(&contentModerationHandlerSettingRepo{values: map[string]string{
				service.SettingKeyRiskControlEnabled: "true",
			}}, audit, nil, nil, nil, nil, nil, nil)
			h := NewOpenAIGatewayHandler(gw, service.NewConcurrencyService(nil), billing, &service.APIKeyService{}, nil, nil, moderation, nil, cfg)

			sink := &responsesMeteringSink{}
			r := gin.New()
			r.Use(middleware.TaskMeteringIngress(sink, secret), middleware.RequestLogger(), middleware.ClientRequestID(), func(c *gin.Context) {
				group := &service.Group{ID: 42, RateMultiplier: 1, Platform: service.PlatformOpenAI}
				c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: tc.keyID, GroupID: &group.ID, Group: group, User: &service.User{ID: 100}})
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100})
				c.Next()
			}, middleware.RecordTaskMetering)
			r.POST("/v1/responses", h.Responses)
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.1","stream":true,"input":"hello"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Client-Request-ID", "caller-supplied")
			req.Header.Set("X-Request-ID", tc.auditID)
			if tc.header != "" {
				req.Header.Set("X-Task-Metering", tc.header)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			require.Contains(t, rec.Body.String(), "response.failed")
			require.Len(t, upstream.snapshot(), 1)
			require.Equal(t, tc.auditID, rec.Header().Get("X-Request-Id"))
			require.Eventually(t, func() bool { return len(usage.snapshot()) > 0 }, 2*time.Second, time.Millisecond)
			events := audit.logSnapshot()
			require.Len(t, events, 1)
			require.Equal(t, tc.auditID, events[0].RequestID)
			logs := usage.snapshot()
			require.Len(t, logs, 1)
			bill := logs[0]
			require.Equal(t, tc.keyID, bill.APIKeyID)
			require.Equal(t, service.RequestTypeCyberBlocked, bill.RequestType)
			require.Equal(t, 1200, bill.InputTokens)
			require.Equal(t, 300, bill.OutputTokens)
			require.Positive(t, bill.ActualCost)
			if tc.trusted {
				require.Len(t, sink.records, 1)
				clientID := rec.Header().Get("X-Client-Request-ID")
				require.NotEmpty(t, clientID)
				require.NotEqual(t, "caller-supplied", clientID)
				require.Equal(t, "client:"+clientID, sink.records[0].RequestID)
				require.Equal(t, sink.records[0].RequestID, bill.RequestID)
			} else {
				require.Empty(t, sink.records)
				require.Equal(t, tc.auditID, bill.RequestID)
			}
		})
	}
}
