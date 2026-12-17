//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/stretchr/testify/require"
)

func TestOpenCodeGoCacheUsage(t *testing.T) {
	for _, tc := range []struct {
		status  string
		applied bool
		err     error
	}{
		{"applied", true, nil},
		{"not_applied", false, nil},
		{"failed", false, errors.New("private-billing-error")},
	} {
		t.Run(tc.status, func(t *testing.T) {
			sink, release := captureStructuredLog(t)
			defer release()
			repo := &openAIRecordUsageLogRepoStub{inserted: true}
			billing := &openAIRecordUsageBillingRepoStub{
				result: &UsageBillingApplyResult{Applied: tc.applied},
				err:    tc.err,
			}
			svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(repo, billing, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "opaque-correlator")
			ttft := 123
			result := &OpenAIForwardResult{
				Model: "deepseek-flash", UpstreamModel: "deepseek-v4.1-flash",
				RequestID: "private-upstream-id", FirstTokenMs: &ttft, Stream: true,
				Usage: OpenAIUsage{InputTokens: 100, CacheReadInputTokens: 70, CacheCreationInputTokens: 5, OutputTokens: 8},
				openCodeCache: &openCodeCacheObservation{
					Mode: "shadow", Arm: "shadow", Source: "random_uuid", Partial: tc.err != nil,
					Candidate: "f1", Anchor: "f2", Actual: "f3", Epoch: "day", Bucket: 45, RolloutPercent: 10,
				},
			}
			err := svc.RecordUsage(ctx, &OpenAIRecordUsageInput{
				Result: result, APIKey: &APIKey{ID: 7, Key: "private-credential"}, User: &User{ID: 2},
				Account:         &Account{ID: 9, Platform: PlatformOpenCodeGo, Type: AccountTypeAPIKey},
				InboundEndpoint: "/v1/messages", UpstreamEndpoint: "/v1/chat/completions",
				SessionID: "private-session", RequestPayloadHash: "private-payload-hash",
			})
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, 1, repo.calls)
			require.Equal(t, 1, billing.calls)
			require.Equal(t, "client:opaque-correlator", repo.lastLog.RequestID)

			sink.mu.Lock()
			defer sink.mu.Unlock()
			var events []map[string]any
			for _, event := range sink.events {
				if event.Message == "opencode_go_cache_usage" {
					var persisted *OpsInsertSystemLogInput
					index := NewOpsSystemLogSink(&opsRepoMock{
						BatchInsertSystemLogsFn: func(_ context.Context, batch []*OpsInsertSystemLogInput) (int64, error) {
							persisted = batch[0]
							return int64(len(batch)), nil
						},
					})
					index.WriteLogEvent(event)
					require.Len(t, index.queue, 1)
					count, flushErr := index.flushBatch(ctx, []*logger.LogEvent{<-index.queue})
					index.Stop()
					require.NoError(t, flushErr)
					require.EqualValues(t, 1, count)
					require.Equal(t, openCodeCacheComponent, persisted.Component)
					require.EqualValues(t, 7, *persisted.APIKeyID)
					require.Empty(t, persisted.RequestID)
					var extra map[string]any
					require.NoError(t, json.Unmarshal([]byte(persisted.ExtraJSON), &extra))
					require.Equal(t, event.Fields["request_id_hash"], extra["request_id_hash"])
					require.Equal(t, "f1", extra["candidate"])
					require.NotContains(t, persisted.ExtraJSON, "private-")
					events = append(events, event.Fields)
				}
			}
			require.Len(t, events, 1)
			fields := events[0]
			require.NotContains(t, fmt.Sprint(fields), "private-")
			require.NotContains(t, fmt.Sprint(fields), "opaque-correlator")
			require.Equal(t, "4c288956621d12d80f541c6cd7b1d98f", fields["request_id_hash"])
			require.Equal(t, tc.status, fields["billing_status"])
			require.Equal(t, tc.err != nil, fields["partial"])
			require.Equal(t, int64(7), fields["api_key_id"])
			require.Equal(t, int64(9), fields["account_id"])
			require.Equal(t, "/v1/messages", fields["inbound_endpoint"])
			require.Equal(t, "deepseek-v4.1-flash", fields["upstream_model"])
			require.EqualValues(t, 25, fields["input_tokens"])
			require.EqualValues(t, 70, fields["cache_read_tokens"])
			require.EqualValues(t, 5, fields["cache_creation_tokens"])
			require.EqualValues(t, ttft, fields["first_token_ms"])
			require.Equal(t, "f3", fields["actual"])
			require.EqualValues(t, 45, fields["bucket"])
		})
	}
}

func TestOpenCodeGoCacheUsageSilentWithoutExperiment(t *testing.T) {
	sink, release := captureStructuredLog(t)
	defer release()
	result := &OpenAIForwardResult{}
	result.logOpenCodeCacheUsage(&UsageLog{}, "applied")
	result.openCodeCache = &openCodeCacheObservation{Mode: OpenCodeGoCacheModeOff}
	result.logOpenCodeCacheUsage(&UsageLog{}, "applied")
	require.False(t, sink.ContainsMessage("opencode_go_cache_usage"))
}
