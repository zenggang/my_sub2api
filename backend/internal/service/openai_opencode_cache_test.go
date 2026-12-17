//go:build unit

package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOpenCodeGoCacheStableRollout(t *testing.T) {
	const first = `{"model":"deepseek-v4.1-flash","tools":[{"type":"function","function":{"name":"lookup"}}],"messages":[{"role":"system","content":"A"},{"role":"user","content":"lookup order"}]}`
	const next = `{"tools":[{"function":{"name":"lookup"},"type":"function"}],"model":"deepseek-v4.1-flash","messages":[{"role":"system","content":"A"},{"role":"user","content":"lookup order"},{"role":"assistant","content":"ok"},{"role":"tool","content":"result"},{"role":"system","content":"reminder"},{"role":"user","content":"next"}]}`
	now := time.Date(2026, 12, 16, 22, 0, 0, 0, time.UTC)
	decide := func(input string, key int64, percent int, at time.Time) (string, *openCodeCacheObservation) {
		return decideOpenCodeCacheSession(OpenCodeGoCacheSettings{"active", percent}, key, openCodeSessionHint{}, []byte(input), at)
	}
	id, base := decide(first, 17, 100, now)
	require.Equal(t, "treatment", base.Arm)
	require.Equal(t, "content_derived", base.Source)
	require.Equal(t, base.Actual, base.Candidate)
	require.NotEqual(t, id, base.Actual)
	require.NotEqual(t, base.Anchor, base.Candidate)
	require.True(t, base.Bucket >= 0 && base.Bucket < 100)
	// 同样的 UUID 要复现实测原型，不能用随进程变化的日志盐做分桶。
	seed := deriveOpenAIAnchoredContentSessionSeed([]byte(first))
	require.Equal(t, generateSessionUUID(fmt.Sprintf("opencode-go:v1:17:%x", sha256.Sum256([]byte(seed)))), id)
	control, c := decide(next, 17, base.Bucket, now)
	require.Equal(t, "control", c.Arm)
	require.NotEqual(t, id, control)
	require.Equal(t, base.Candidate, c.Candidate)
	require.Equal(t, base.Anchor, c.Anchor)
	later, obs := decide(next, 17, base.Bucket+1, now.Add(24*time.Hour))
	require.Equal(t, id, later)
	require.Equal(t, base.Bucket, obs.Bucket)
	require.NotEqual(t, base.Epoch, obs.Epoch)
	require.NotEqual(t, base.Actual, obs.Actual)
	other, otherObs := decide(first, 18, 100, now)
	require.NotEqual(t, id, other)
	require.NotEqual(t, base.Anchor, otherObs.Anchor)
	for _, change := range []string{strings.Replace(first, "lookup order", "lookup inventory", 1), strings.Replace(first, "lookup", "search", 1), strings.Replace(first, `"A"`, `"B"`, 1)} {
		other, _ = decide(change, 17, 100, now)
		require.NotEqual(t, id, other)
	}
}

func TestOpenCodeGoCacheShadowCalibration(t *testing.T) {
	cfg := OpenCodeGoCacheSettings{"shadow", 100}
	now := time.Now()
	compare := func(session, system string) *openCodeCacheObservation {
		body := []byte(fmt.Sprintf(`{"model":"deepseek-v4.1-flash","messages":[{"role":"system","content":%q},{"role":"user","content":"continue"}]}`, system))
		id, o := decideOpenCodeCacheSession(cfg, 41, openCodeSessionHint{session, "explicit_header"}, body, now)
		require.Equal(t, session, id)
		require.Equal(t, "existing", o.Arm)
		require.Equal(t, -1, o.Bucket)
		require.NotEmpty(t, o.Candidate)
		require.NotContains(t, fmt.Sprint(o), session)
		return o
	}
	a := compare("private-session-one", "project-A")
	b := compare("private-session-two", "project-A")
	d := compare("private-session-one", "project-B")
	require.Equal(t, a.Candidate, b.Candidate)
	require.NotEqual(t, a.Actual, b.Actual)
	require.Equal(t, a.Actual, d.Actual)
	require.NotEqual(t, a.Candidate, d.Candidate)
	require.Equal(t, a.Anchor, d.Anchor)
}

func TestOpenCodeGoCacheFallbackAndScope(t *testing.T) {
	cfg := OpenCodeGoCacheSettings{"active", 100}
	for _, tc := range []struct {
		key              int64
		messages, reason string
	}{
		{0, `[{"role":"user","content":"x"}]`, "missing_key"},
		{1, `[{"role":"system","content":"prompt"}]`, "no_anchor"},
		{1, `[{"role":"user","content":" "},{"role":"user","content":"later"}]`, "no_anchor"},
		{1, `[{"role":"user","content":[]}]`, "no_anchor"},
		{1, `[{"role":"user","content":[{"text":"hello","text":"duplicate"}]}]`, "invalid_prefix"},
	} {
		body := []byte(fmt.Sprintf(`{"model":"deepseek-v4.1-flash","messages":%s}`, tc.messages))
		id, o := decideOpenCodeCacheSession(cfg, tc.key, openCodeSessionHint{}, body, time.Now())
		require.NoError(t, uuid.Validate(id))
		require.Equal(t, "random_uuid", o.Source)
		require.Equal(t, "ineligible", o.Arm)
		require.Equal(t, tc.reason, o.Reason)
		require.Empty(t, o.Candidate)
		require.Equal(t, -1, o.Bucket)
	}
	repo := &panelRateLimitSettingRepo{values: map[string]string{SettingKeyOpenCodeGoCache: `{"mode":"active","rollout_percent":100}`}}
	svc := &OpenAIGatewayService{settingService: &SettingService{settingRepo: repo}}
	body := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"lookup"}]}`)
	const path = "/v1/chat/completions"
	for _, tc := range []struct{ platform, mode, model, path string }{
		{PlatformOpenCodeGo, AccountModeZen, openCodeCacheModel, path},
		{PlatformOpenCodeGo, AccountModeGo, "kimi-k3", path},
		{PlatformDeepseek, "", openCodeCacheModel, path},
		{PlatformOpenAI, "", openCodeCacheModel, path},
		{PlatformOpenCodeGo, AccountModeGo, openCodeCacheModel, "/v1/responses/compact"},
		{PlatformOpenCodeGo, AccountModeGo, openCodeCacheModel, "/v1/messages/count_tokens"},
		{PlatformOpenCodeGo, AccountModeGo, openCodeCacheModel, "/api/v1/admin/accounts/1/test"},
	} {
		c := openAIChatSessionTestContext(tc.path, 7, nil, body)
		a := &Account{Type: AccountTypeAPIKey, Platform: tc.platform, Credentials: map[string]any{"account_mode": tc.mode}}
		h := make(http.Header)
		o := svc.applyOpenCodeChatSession(context.Background(), c, a, "https://relay.example.com"+path, tc.model, h, body)
		require.Nil(t, o)
		if !a.IsOpenCodeGoPlan() {
			require.Empty(t, h.Get(openCodeSessionHeader))
		}
	}
	require.Zero(t, repo.getValueCalls)
	a := &Account{Type: AccountTypeAPIKey, Platform: PlatformOpenCodeGo}
	c := openAIChatSessionTestContext(path, 7, nil, body)
	h := http.Header{"x-opencode-session": []string{"preset"}}
	obs := svc.applyOpenCodeChatSession(context.Background(), c, a, DefaultOpenCodeGoBaseURL+path, openCodeCacheModel, h, body)
	requireSingleOpenCodeSessionHeader(t, h, "preset")
	require.Equal(t, "account_override", obs.Source)
	rememberOpenCodeInboundBody(c, []byte(`{"metadata":{"user_id":"previous"}}`))
	obs = svc.applyOpenCodeChatSession(context.Background(), c, a, DefaultOpenCodeGoBaseURL+path, openCodeCacheModel, h, body)
	requireSingleOpenCodeSessionHeader(t, h, "previous")
	require.Equal(t, "metadata", obs.Source)
}

func TestOpenCodeGoCacheMixedContent(t *testing.T) {
	image := `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("a", 1<<20) + `"}}`
	trial := func(parts string, tool string) *openCodeCacheObservation {
		body := []byte(fmt.Sprintf(`{"model":%q,"tools":[{"type":"function","function":{"name":%q}}],"messages":[{"role":"user","content":[%s]}]}`, openCodeCacheModel, tool, parts))
		_, o := decideOpenCodeCacheSession(OpenCodeGoCacheSettings{"shadow", 0}, 42, openCodeSessionHint{}, body, time.Now())
		return o
	}
	require.Equal(t, "no_anchor", trial(image, "lookup").Reason)
	mixed := image + `,{"type":"text","text":"inspect"}`
	first := trial(mixed, "lookup")
	second := trial(mixed, "search")
	require.Equal(t, "shadow", first.Arm)
	require.NotEmpty(t, first.Tools)
	require.NotEqual(t, first.Tools, second.Tools)
	require.NotEqual(t, first.Candidate, second.Candidate)
	require.Equal(t, first.Anchor, second.Anchor)
}

func BenchmarkOpenCodeGoCacheCandidate(b *testing.B) {
	for _, size := range []int{50000, 150000, 300000} {
		for _, first := range []bool{true, false} {
			b.Run(fmt.Sprintf("%d_numbers/first=%t", size, first), func(b *testing.B) {
				one, two := "hello", strings.Repeat("123,", size)
				if first {
					one, two = two, one
				}
				body := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"%s"},{"role":"assistant","content":"ok"},{"role":"user","content":"%s"}]}`, openCodeCacheModel, one, two))
				cfg := OpenCodeGoCacheSettings{"active", 100}
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					_, obs := decideOpenCodeCacheSession(cfg, 17, openCodeSessionHint{}, body, time.Now())
					if obs.Arm != "treatment" {
						b.Fatal(obs.Reason)
					}
				}
			})
		}
	}
}

func TestOpenCodeGoCacheRetryAndLiveDisable(t *testing.T) {
	ctx := context.Background()
	settings := &SettingService{settingRepo: &panelRateLimitSettingRepo{}}
	svc := &OpenAIGatewayService{settingService: settings}
	body := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hello"}]}`)
	c := openAIChatSessionTestContext("/v1/chat/completions", 7, nil, body)
	send := func(account *Account) (string, *openCodeCacheObservation) {
		h := make(http.Header)
		o := svc.applyOpenCodeChatSession(ctx, c, account, "https://relay.example.com/v1/chat/completions", openCodeCacheModel, h, body)
		return h.Get(openCodeSessionHeader), o
	}
	go1 := &Account{ID: 1, Platform: PlatformOpenCodeGo, Type: AccountTypeAPIKey}
	go2 := &Account{ID: 2, Platform: PlatformOpenCodeGo, Type: AccountTypeAPIKey}
	require.NoError(t, settings.SetOpenCodeGoCacheSettings(ctx, OpenCodeGoCacheSettings{"active", 100}))
	id, one := send(go1)
	swapped, two := send(go2)
	require.Equal(t, id, swapped)
	require.NotSame(t, one, two)
	require.Equal(t, one.Actual, two.Actual)
	other, skipped := send(&Account{Platform: PlatformDeepseek, Type: AccountTypeAPIKey})
	require.Empty(t, other)
	require.Nil(t, skipped)
	result := &OpenAIForwardResult{}
	two.attach(result, context.Canceled)
	require.True(t, result.openCodeCache.Partial)
	require.False(t, one.Partial)
	require.Empty(t, ExtractClientSessionID(c))
	require.NoError(t, settings.SetOpenCodeGoCacheSettings(ctx, OpenCodeGoCacheSettings{"off", 0}))
	old, off := send(go1)
	require.NotEqual(t, id, old)
	require.NoError(t, uuid.Validate(old))
	require.Nil(t, off)
}
