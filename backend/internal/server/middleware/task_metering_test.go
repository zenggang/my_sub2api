package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const meteringTestKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func meteringMessage(now int64) string {
	return fmt.Sprintf("v1.%d.11.%s.3.ebc86a63-c626-4120-88e3-4823af83f3a2.9e8d7a43-1f6b-45a2-afe5-d5f93a6d1c4c.fallback.specialist.%d", now, strings.Repeat("b", 64), now*1000+123)
}

func signedMeteringMessage(message string) string {
	mac := hmac.New(sha256.New, []byte(meteringTestKey))
	mac.Write([]byte(message))
	return fmt.Sprintf("%s.%x", message, mac.Sum(nil))
}

func TestTaskMeteringSignatureAndClock(t *testing.T) {
	const now = 1797727548
	// Independent Node HMAC-SHA256 fixture.
	msg := meteringMessage(now)
	header := msg + ".42e0e693e0449fdf1f6fdcff14419f38f45ee3cc5c0165f9a32c78b57328871c"
	for _, offset := range []int64{-301, -300, 0, 300, 301} {
		request, ok := verifyTaskMetering(header, []byte(meteringTestKey), now+offset)
		require.Equal(t, offset >= -300 && offset <= 300, ok)
		if ok {
			require.Equal(t, service.TaskMeteringRequest{
				Scope: strings.Repeat("b", 64), BranchID: "ebc86a63-c626-4120-88e3-4823af83f3a2", AttemptID: "9e8d7a43-1f6b-45a2-afe5-d5f93a6d1c4c",
				Route: "fallback", Role: "specialist", ExecutionEpoch: 3, StartedMS: 1797727548123, APIKeyID: 11,
			}, request)
		}
	}
	for i, value := range []string{"v2", "invalid", "011", strings.Repeat("B", 64), "0", "invalid", "INVALID", "other", "anonymous", "123"} {
		parts := strings.Split(msg, ".")
		parts[i] = value
		_, ok := verifyTaskMetering(signedMeteringMessage(strings.Join(parts, ".")), []byte(meteringTestKey), now)
		require.False(t, ok)
	}
}

type meteringSink struct {
	t                  *testing.T
	accepted, unbilled []service.TaskMeteringRequest
	err                error
}

func (m *meteringSink) Record(ctx context.Context, r service.TaskMeteringRequest) error {
	m.t.Helper()
	deadline, ok := ctx.Deadline()
	require.True(m.t, ok)
	require.LessOrEqual(m.t, time.Until(deadline), meteringWriteTimeout)
	require.NoError(m.t, ctx.Err())
	m.accepted = append(m.accepted, r)
	return m.err
}

func (m *meteringSink) MarkNotBilled(ctx context.Context, r service.TaskMeteringRequest) error {
	m.unbilled = append(m.unbilled, r)
	return nil
}

func TestTaskMeteringOnlyBindsAuthenticatedResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	signed := signedMeteringMessage(meteringMessage(time.Now().Unix()))
	for _, tc := range []struct {
		name, path, key string
		values          []string
		authKey         int64
		want            int
	}{
		{"signed", "/v1/responses", meteringTestKey, []string{signed}, 11, 1},
		{"compact", "/responses/compact", meteringTestKey, []string{signed}, 11, 1},
		{"mismatched key", "/responses", meteringTestKey, []string{signed}, 12, 0},
		{"no auth", "/responses", meteringTestKey, []string{signed}, 0, 0},
		{"disabled", "/responses", "", []string{signed}, 11, 0},
		{"weak key", "/responses", "short", []string{signed}, 11, 0},
		{"tampered", "/responses", meteringTestKey, []string{strings.Replace(signed, "fallback", "primary", 1)}, 11, 0},
		{"duplicate", "/responses", meteringTestKey, []string{signed, signed}, 11, 0},
		{"unsigned", "/responses", meteringTestKey, nil, 11, 0},
		{"internal", "/v1/systemone", meteringTestKey, []string{signed}, 11, 0},
		{"preflight", "/v1/responses/input_tokens", meteringTestKey, []string{signed}, 11, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &meteringSink{t: t}
			r := gin.New()
			r.Use(TaskMeteringIngress(repo, tc.key), ClientRequestID(), func(c *gin.Context) {
				require.Empty(t, c.Request.Header.Values(taskMeteringHeader))
				if tc.authKey > 0 {
					c.Set(string(ContextKeyAPIKey), &service.APIKey{ID: tc.authKey})
				}
				c.Next()
			}, RecordTaskMetering)
			r.POST(tc.path, func(c *gin.Context) {
				require.Len(t, repo.accepted, tc.want)
				id := c.Writer.Header().Get(clientRequestIDHeader)
				require.Equal(t, tc.want > 0, MatchesTaskMetering(c, tc.authKey, id))
				require.False(t, MatchesTaskMetering(c, tc.authKey, "another-request"))
				c.AbortWithStatus(http.StatusTooManyRequests)
			})
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			for _, header := range tc.values {
				req.Header.Add(taskMeteringHeader, header)
			}
			req.Header.Set(clientRequestIDHeader, "untrusted")
			ctx, cancel := context.WithCancel(req.Context())
			cancel()
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req.WithContext(ctx))
			require.Equal(t, http.StatusTooManyRequests, w.Code)
			require.Empty(t, repo.unbilled)
			require.NotEqual(t, "untrusted", w.Header().Get(clientRequestIDHeader))
			if tc.want > 0 {
				require.Equal(t, "client:"+w.Header().Get(clientRequestIDHeader), repo.accepted[0].RequestID)
			}
		})
	}
}

func TestTaskMeteringIgnoresWebSocketUpgrade(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &meteringSink{t: t}
	r := gin.New()
	r.Use(TaskMeteringIngress(repo, meteringTestKey), ClientRequestID(), func(c *gin.Context) {
		c.Set(string(ContextKeyAPIKey), &service.APIKey{ID: 11})
		c.Next()
	}, RecordTaskMetering)
	r.GET("/v1/responses", func(c *gin.Context) {
		require.False(t, MatchesTaskMetering(c, 11, c.Writer.Header().Get(clientRequestIDHeader)))
		require.Empty(t, c.Request.Header.Values(taskMeteringHeader))
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set(taskMeteringHeader, signedMeteringMessage(meteringMessage(time.Now().Unix())))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Empty(t, repo.accepted)
}

func TestTaskMeteringNotBilledRequiresExplicitAdmissionDecision(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		body     string
		err      error
		status   int
		unbilled int
	}{
		{`{"model":"blocked"}`, nil, 404, 1},
		{`{"model":"allowed","service_tier":"fast","service_tier":"default"}`, nil, 400, 1},
		{`{"model":"allowed"}`, nil, 404, 0},
		{`{"model":"allowed"}`, errors.New("database offline"), 404, 0},
	} {
		repo := &meteringSink{t: t, err: tc.err}
		r := gin.New()
		r.Use(TaskMeteringIngress(repo, meteringTestKey), ClientRequestID(), func(c *gin.Context) {
			c.Set(string(ContextKeyAPIKey), &service.APIKey{ID: 11, Group: &service.Group{ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"allowed"}}}})
			c.Next()
		}, RecordTaskMetering, GroupModelAllowlist(), RejectConflictingRequestFields())
		r.POST("/responses", func(c *gin.Context) {
			// The optional evidence store can be down. The authenticated server
			// ID must still agree with the charge when the caller gets headers.
			require.True(t, MatchesTaskMetering(c, 11, c.Writer.Header().Get(clientRequestIDHeader)))
			c.AbortWithStatus(404)
		})
		req := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(taskMeteringHeader, signedMeteringMessage(meteringMessage(time.Now().Unix())))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, tc.status, w.Code)
		require.Len(t, repo.accepted, 1)
		require.Len(t, repo.unbilled, tc.unbilled)
		if tc.unbilled > 0 {
			require.Equal(t, repo.accepted, repo.unbilled)
		}
	}
}
