//go:build unit

package routes

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

const policyOpenAIID int64 = 58

// 仓储返回已按模式算好的排除结果。终检变更模拟候选快照之后管理员移出白名单。
type compositePoolUserPolicy struct {
	service.AccountUserPauseRepository
	t                     *testing.T
	cache                 *countingConcurrencyCache
	excluded              bool
	removedAfterSelection bool
	failAtAdmission       bool
	reads, checks         int
}

func (p *compositePoolUserPolicy) PausedAccountIDs(_ context.Context, uid int64) (map[int64]struct{}, error) {
	require.Equal(p.t, poolPolicyUserID, uid)
	p.reads++
	if p.excluded {
		return map[int64]struct{}{policyOpenAIID: {}}, nil
	}
	return map[int64]struct{}{}, nil
}

func (p *compositePoolUserPolicy) IsPaused(_ context.Context, aid, uid int64) (bool, error) {
	require.Equal(p.t, poolPolicyUserID, uid)
	require.Equal(p.t, policyOpenAIID, aid)
	require.Greater(p.t, p.cache.acquireAccountCalls.Load(), p.cache.releaseAccountCalls.Load(), "must recheck after acquiring the account slot")
	p.checks++
	if p.failAtAdmission {
		return false, errors.New("policy store unavailable")
	}
	if p.removedAfterSelection {
		p.excluded = true
	}
	return p.excluded, nil
}

func TestCompositePoolAccountUserPolicy(t *testing.T) {
	for _, endpoint := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"stream":false}`},
		{"/v1/responses", `{"model":"gpt-5.4","input":"hi","stream":false}`},
		{"/v1/messages", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"max_tokens":10,"stream":false}`},
	} {
		for _, tc := range []struct {
			name                                string
			sameFamily, excluded, removed, fail bool
			wantAccount                         int64
			wantChecks                          int
			wantSlots                           int64
		}{
			{name: "cross_family_excluded", excluded: true, wantAccount: 77, wantSlots: 1},
			{name: "cross_family_allowed", wantAccount: policyOpenAIID, wantChecks: 1, wantSlots: 1},
			{name: "cross_family_removed_after_selection", removed: true, wantAccount: 77, wantChecks: 1, wantSlots: 2},
			{name: "cross_family_admission_error", fail: true, wantChecks: 1, wantSlots: 1},
			{name: "same_family_excluded", sameFamily: true, excluded: true, wantAccount: 77, wantSlots: 1},
		} {
			t.Run(tc.name+endpoint.path, func(t *testing.T) {
				oa := newPoolPolicyAccountWithMapping(policyOpenAIID, service.PlatformOpenAI, 0, map[string]any{"gpt-5.4": "gpt-5.4"})
				oa.Type = service.AccountTypeOAuth
				oa.Credentials["access_token"] = "fixture-only"
				platform, model := service.PlatformAnthropic, "claude-sonnet-4-5"
				if tc.sameFamily {
					platform, model = service.PlatformOpenCodeGo, "deepseek-v4"
				}
				sibling := newPoolPolicyAccountWithMapping(77, platform, 20, map[string]any{"gpt-5.4": model})
				accounts := []service.Account{oa, sibling}
				cache := &countingConcurrencyCache{}
				upstream := &captureUpstream{}
				router, gateway := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
					group:    newPoolPolicyGroup(func(g *service.Group) { g.AllowMessagesDispatch = true }),
					accounts: accounts,
					cache:    cache,
					upstream: upstream,
				})
				policy := &compositePoolUserPolicy{
					t: t, cache: cache, excluded: tc.excluded,
					removedAfterSelection: tc.removed, failAtAdmission: tc.fail,
				}
				gateway.SetAccountUserPauseService(service.NewAccountUserPauseService(policy, nil))
				w := postPoolPolicyRequest(t, router, endpoint.path, endpoint.body)
				captured := upstream.capturedSnapshot()
				if tc.fail {
					require.Len(t, captured, 0, "policy errors cannot forward or fail over")
					require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
				} else {
					require.Len(t, captured, 1, w.Body.String())
					require.Equal(t, tc.wantAccount, captured[0].accountID)
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				}
				require.Positive(t, policy.reads)
				require.Equal(t, tc.wantChecks, policy.checks)
				require.Equal(t, tc.wantSlots, cache.acquireAccountCalls.Load())
				require.Equal(t, tc.wantSlots, cache.releaseAccountCalls.Load())
			})
		}
	}
}
