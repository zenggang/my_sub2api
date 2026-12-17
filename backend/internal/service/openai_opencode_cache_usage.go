package service

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

const openCodeCacheUsageEvent = "opencode_go_cache_usage"
const openCodeCacheComponent = "gateway.opencode_go_cache"

// 只在最终用量归属已确定时观测。billing_status 表示计费结果，异步日志是否落库需另行对账。
func (r *OpenAIForwardResult) logOpenCodeCacheUsage(usage *UsageLog, billingStatus string) {
	obs := r.openCodeCache
	if obs == nil || obs.Mode == OpenCodeGoCacheModeOff {
		return
	}
	// 计费 ID 可能来自客户端或上游，不直接写日志。使用 SHA-256 前 16 字节与 api_key_id 联合对账。
	id := sha256.Sum256([]byte(usage.RequestID))
	logger.L().Info(openCodeCacheUsageEvent,
		zap.String("component", openCodeCacheComponent),
		zap.String("platform", PlatformOpenCodeGo),
		zap.String("model", openCodeCacheModel),
		zap.String("policy_version", "v1"),
		zap.String("request_id_hash", hex.EncodeToString(id[:16])),
		zap.Int64("api_key_id", usage.APIKeyID),
		zap.Int64("account_id", usage.AccountID),
		zap.Stringp("inbound_endpoint", usage.InboundEndpoint),
		zap.Stringp("upstream_endpoint", usage.UpstreamEndpoint),
		zap.String("upstream_model", upstreamSentModel(usage.Model, optionalStringValue(usage.UpstreamModel))),
		zap.Bool("stream", usage.Stream),
		zap.Bool("partial", obs.Partial),
		zap.Bool("client_disconnect", r.ClientDisconnect),
		zap.String("billing_status", billingStatus),
		zap.Int("input_tokens", usage.InputTokens),
		zap.Int("cache_creation_tokens", usage.CacheCreationTokens),
		zap.Int("cache_read_tokens", usage.CacheReadTokens),
		zap.Intp("first_token_ms", usage.FirstTokenMs),
		zap.String("mode", obs.Mode),
		zap.String("arm", obs.Arm),
		zap.String("source", obs.Source),
		zap.String("candidate", obs.Candidate),
		zap.String("anchor", obs.Anchor),
		zap.String("tools_fingerprint", obs.Tools),
		zap.String("actual", obs.Actual),
		zap.String("reason", obs.Reason),
		zap.String("epoch", obs.Epoch),
		zap.Int("bucket", obs.Bucket),
		zap.Int("rollout_percent", obs.RolloutPercent),
	)
}
