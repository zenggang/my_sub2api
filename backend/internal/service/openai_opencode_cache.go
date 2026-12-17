package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const openCodeCacheModel = "deepseek-v4.1-flash"

// 仅传递本次尝试的脱敏标记。不要存入客户端 session_id 或复用为调度/管理身份。
type openCodeCacheObservation struct {
	Mode, Arm, Source, Reason               string
	Epoch, Candidate, Anchor, Actual, Tools string
	Bucket, RolloutPercent                  int
	Partial                                 bool
}

func (o *openCodeCacheObservation) attach(result *OpenAIForwardResult, err error) {
	if o != nil && result != nil {
		o.Partial = err != nil
		result.openCodeCache = o
	}
}

// 最终账号及上游协议已确定。其他供应商、Zen、探针、压缩和计数请求沿用原路径。
func (s *OpenAIGatewayService) applyOpenCodeChatSession(ctx context.Context, c *gin.Context, account *Account, targetURL, model string, headers http.Header, body []byte) *openCodeCacheObservation {
	if account.IsOpenCodeGoPlan() && account.Type == AccountTypeAPIKey && model == openCodeCacheModel && isOpenCodeCacheInference(c) {
		cfg := s.settingService.OpenCodeGoCacheRuntime(ctx)
		if cfg.Mode == OpenCodeGoCacheModeShadow || cfg.Mode == OpenCodeGoCacheModeActive {
			hint := resolveOpenCodeSession(c, headers, body)
			id, obs := decideOpenCodeCacheSession(cfg, getAPIKeyIDFromContext(c), hint, body, time.Now())
			setOpenCodeSessionHeader(headers, id)
			return obs
		}
	}
	applyOpenCodeSessionHeader(c, account, targetURL, headers, body)
	return nil
}

func isOpenCodeCacheInference(c *gin.Context) bool {
	if c == nil || c.Request == nil || c.Request.Method != http.MethodPost || c.Request.URL == nil {
		return false
	}
	path := strings.TrimRight(c.Request.URL.Path, "/")
	return strings.HasSuffix(path, "/chat/completions") || strings.HasSuffix(path, "/messages") || strings.HasSuffix(path, "/responses")
}

// 已有显式值只在 shadow 下计算对照，用来测量候选的误拆分、误合并。
// 分桶和实际出站 UUID 不使用观测盐，确保重启、跨日、切换 Go 账号时保持一致。
func decideOpenCodeCacheSession(cfg OpenCodeGoCacheSettings, keyID int64, hint openCodeSessionHint, body []byte, now time.Time) (string, *openCodeCacheObservation) {
	obs := &openCodeCacheObservation{Mode: cfg.Mode, RolloutPercent: cfg.RolloutPercent, Bucket: -1, Epoch: openCodeCacheEpoch(now)}
	id := hint.id
	obs.Source = hint.source
	var candidate string
	if id == "" || cfg.Mode == OpenCodeGoCacheModeShadow {
		candidate = obs.deriveCandidate(keyID, body)
	}
	switch {
	case id != "":
		obs.Arm = "existing"
	case candidate == "":
		obs.Arm = "ineligible"
	default:
		obs.Bucket = int(xxhash.Sum64String(candidate) % 100)
		switch {
		case cfg.Mode == OpenCodeGoCacheModeShadow:
			obs.Arm = "shadow"
		case cfg.Mode == OpenCodeGoCacheModeActive && obs.Bucket < cfg.RolloutPercent:
			obs.Arm, obs.Source = "treatment", "content_derived"
			id = candidate
		default:
			obs.Arm = "control"
		}
	}
	if id == "" {
		id, obs.Source = uuid.NewString(), "random_uuid"
	}
	obs.Actual = obs.fingerprint(keyID, id)
	return id, obs
}

// 取转换后的 Chat 首问，避免 Messages 首轮临时 cache_control 与后续纯文本表示的差异。
// 复用现有的规范化写入器，不拼接整段历史。无法确定首问时宁可保持随机，也不将全 Key 的流量合并。
func (o *openCodeCacheObservation) deriveCandidate(keyID int64, body []byte) string {
	if keyID <= 0 {
		o.Reason = "missing_key"
		return ""
	}
	fields, _, ok := scanOpenAISessionRootFields(body)
	if !ok || fields.model.String() != openCodeCacheModel || !fields.messages.IsArray() {
		o.Reason = "invalid_chat"
		return ""
	}
	var first gjson.Result
	fields.messages.ForEach(func(_, msg gjson.Result) bool {
		if msg.Get("role").String() != "user" {
			return true
		}
		first = msg.Get("content")
		return false
	})
	if !openCodeCacheHasText(first) {
		o.Reason = "no_anchor"
		return ""
	}
	h := sha256.New()
	wrote, valid := writeOpenAIContentSessionSeedFromFields(h, fields, contentSessionSeedPrefix)
	if !valid || !wrote {
		o.Reason = "invalid_prefix"
		return ""
	}
	candidate := generateSessionUUID(fmt.Sprintf("opencode-go:v1:%d:%x", keyID, h.Sum(nil)))
	// 仅用于离线比较首问相同、工具或前导指令不同的情况，绝不向上游发送此值。
	h.Reset()
	if !writeCanonicalSeedJSON(h, first.Raw) {
		o.Reason = "invalid_anchor"
		return ""
	}
	o.Anchor = o.fingerprint(keyID, fmt.Sprintf("anchor:%s:%x", openCodeCacheModel, h.Sum(nil)))
	o.Candidate = o.fingerprint(keyID, candidate)
	// 单独记录工具变化，便于在首问不变时区分工具变化和前导指令变化。
	if o.Mode == OpenCodeGoCacheModeShadow {
		h.Reset()
		tools := openAISessionRootFields{tools: fields.tools, functions: fields.functions}
		if wrote, ok := writeOpenAIContentSessionSeedFromFields(h, tools, "tools:"); wrote && ok {
			o.Tools = o.fingerprint(keyID, hex.EncodeToString(h.Sum(nil)))
		}
	}
	return candidate
}

// 纯图没有可靠的文本首问。不要为判断有无锚点反序列化或拷贝整个 base64 图片块。
func openCodeCacheHasText(content gjson.Result) bool {
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String()) != ""
	}
	if !content.IsArray() {
		return false
	}
	found := false
	content.ForEach(func(_, part gjson.Result) bool {
		if part.IsObject() {
			part = part.Get("text")
		}
		found = part.Type == gjson.String && strings.TrimSpace(part.String()) != ""
		return !found
	})
	return found
}

// 每次进程启动更换观测密钥，按 UTC 日隔离指纹。只在同一 epoch 内比较。
var openCodeCacheLogKey = uuid.New()
var openCodeCacheInstance = uuid.NewString()[:8]

func openCodeCacheEpoch(now time.Time) string {
	return now.UTC().Format("20060102") + "-" + openCodeCacheInstance
}

func (o *openCodeCacheObservation) fingerprint(keyID int64, value string) string {
	mac := hmac.New(sha256.New, openCodeCacheLogKey[:])
	fmt.Fprintf(mac, "%s:%d:%s", o.Epoch, keyID, value)
	return hex.EncodeToString(mac.Sum(nil)[:12])
}
