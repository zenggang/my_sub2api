package admin

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func (r *accountPauseAPIRepository) PolicyPage(_ context.Context, aid int64, page, size int) (*service.AccountUserPolicyPage, error) {
	return &service.AccountUserPolicyPage{
		AccountID: aid, Mode: "whitelist", Revision: 2, Page: page, PageSize: size,
		Items: []service.AccountUserPolicyEntry{{UserID: 8}}, Total: 1, Pages: 1,
	}, r.failure
}

func (r *accountPauseAPIRepository) MutatePolicy(_ context.Context, change service.AccountUserPolicyChange) (*service.AccountUserPolicyResult, error) {
	r.change = change
	result := &service.AccountUserPolicyResult{
		AccountID: change.AccountID, UserID: change.UserID, Mode: change.ExpectedMode,
		Revision: change.ExpectedRevision + 1, Changed: true,
	}
	switch change.Action {
	case "mode":
		result.Mode, result.PreviousMode, result.ClearedCount = change.Mode, "blacklist", 3
	case "add":
		result.IsMember, result.Total = true, 1
	}
	return result, r.failure
}

func TestAccountUserPolicyAPIReadSwitchAddAndRemove(t *testing.T) {
	router, repo := newAccountPauseAPI(t)
	call := func(method, path, body string) map[string]any {
		t.Helper()
		w := accountPauseAPICall(router, method, path, body, "")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		data := accountPauseAPIEnvelope(t, w)["data"].(map[string]any)
		require.Equal(t, service.AccountUserPauseScope, data["scope"])
		require.Equal(t, "whitelist", data["mode"])
		require.EqualValues(t, 58, data["account_id"])
		return data
	}
	mode := call("POST", "/policy/mode", `{"account_id":58,"expected_revision":0,"mode":"whitelist"}`)
	require.Equal(t, service.AccountUserPolicyChange{Action: "mode", AccountID: 58, AdminID: 7, Mode: "whitelist"}, repo.change)
	require.Equal(t, "blacklist", mode["previous_mode"])
	require.EqualValues(t, 3, mode["cleared_count"])
	require.EqualValues(t, 0, mode["total"])
	add := call("POST", "/policy/add", `{"account_id":58,"expected_revision":1,"expected_mode":"whitelist","email":" USER@example.com "}`)
	require.Equal(t, service.AccountUserPolicyChange{Action: "add", AccountID: 58, AdminID: 7, UserID: 8, ExpectedMode: "whitelist", ExpectedRevision: 1}, repo.change)
	require.Equal(t, true, add["is_member"])
	page := call("GET", "/policy?account_id=58&page_size=30", "")
	require.EqualValues(t, 2, page["revision"])
	require.EqualValues(t, 30, page["page_size"])
	item := page["items"].([]any)[0].(map[string]any)
	require.Contains(t, item, "added_at")
	require.NotContains(t, item, "paused_at")
	remove := call("POST", "/policy/remove", `{"account_id":58,"expected_revision":2,"expected_mode":"whitelist","user_id":8}`)
	require.Equal(t, service.AccountUserPolicyChange{Action: "remove", AccountID: 58, AdminID: 7, UserID: 8, ExpectedMode: "whitelist", ExpectedRevision: 2}, repo.change)
	require.Equal(t, false, remove["is_member"])
	require.EqualValues(t, 0, remove["total"])
}

func TestAccountUserPolicyAPIRequiresRevisionAndRejectsMixedFields(t *testing.T) {
	router, repo := newAccountPauseAPI(t)
	for _, tc := range []struct{ path, body string }{
		{"/policy/mode", `{"account_id":58,"mode":"whitelist"}`},
		{"/policy/mode", `{"account_id":58,"expected_revision":null,"mode":"whitelist"}`},
		{"/policy/mode", `{"account_id":58,"expected_revision":0,"mode":"whitelist","user_id":8}`},
		{"/policy/add", `{"account_id":58,"expected_revision":0,"user_id":8}`},
		{"/policy/add", `{"account_id":58,"expected_revision":0,"expected_mode":"blacklist","user_id":null,"email":"user@example.com"}`},
		{"/policy/remove", `{"account_id":58,"expected_revision":0,"expected_mode":"whitelist","email":"user@example.com"}`},
		{"/policy/remove?admin_id=22", `{"account_id":58,"expected_revision":0,"expected_mode":"whitelist","user_id":8}`},
	} {
		w := accountPauseAPICall(router, "POST", tc.path, tc.body, "")
		require.Equal(t, http.StatusBadRequest, w.Code, tc.body+" "+w.Body.String())
		require.Equal(t, "INVALID_REQUEST", accountPauseAPIEnvelope(t, w)["reason"])
	}
	for _, role := range []string{"absent", "user"} {
		require.Equal(t, http.StatusForbidden, accountPauseAPICall(router, "GET", "/policy?account_id=58", "", role).Code)
		require.Equal(t, http.StatusForbidden, accountPauseAPICall(router, "POST", "/policy/mode", `{"account_id":58,"expected_revision":0,"mode":"whitelist"}`, role).Code)
	}
	require.Zero(t, repo.change)
}

func TestAccountUserPolicyAPIPropagatesErrors(t *testing.T) {
	router, repo := newAccountPauseAPI(t)
	for _, tc := range []struct {
		err    error
		status int
		reason string
	}{
		{service.ErrAccountUserPolicyChanged, 409, "POLICY_CHANGED"},
		{service.ErrAccountUserPolicyUnsupported, 422, "ACCOUNT_TYPE_UNSUPPORTED"},
		{service.ErrAccountUserPauseResultUnknown, 503, "RESULT_UNKNOWN"},
	} {
		repo.failure = tc.err
		w := accountPauseAPICall(router, "POST", "/policy/mode", `{"account_id":58,"expected_revision":7,"mode":"whitelist"}`, "")
		require.Equal(t, tc.status, w.Code, w.Body.String())
		require.Equal(t, tc.reason, accountPauseAPIEnvelope(t, w)["reason"])
	}
}

func TestAccountUserPolicyObservationIndependentOfLegacySummary(t *testing.T) {
	router, repo := newAccountPauseAPI(t)
	repo.policySummary = &service.AccountUserPolicySummary{
		Available: true, Scope: service.AccountUserPauseScope,
		Accounts: map[int64]service.AccountUserPolicyState{58: {Mode: "whitelist", Revision: 8, ActiveMemberIDs: []int64{}}},
	}
	observe := func() map[string]any {
		t.Helper()
		w := accountPauseAPICall(router, "GET", "/observation", "", "")
		require.Equal(t, http.StatusOK, w.Code)
		data := accountPauseAPIEnvelope(t, w)["data"].(map[string]any)
		require.Contains(t, data, "accounts")
		require.Equal(t, map[string]any{"available": false}, data["pause_summary"])
		return data["user_policy_summary"].(map[string]any)
	}
	summary := observe()
	require.Equal(t, true, summary["available"])
	require.Equal(t, service.AccountUserPauseScope, summary["scope"])
	account := summary["accounts"].(map[string]any)["58"].(map[string]any)
	require.Equal(t, map[string]any{"mode": "whitelist", "revision": float64(8), "member_count": float64(0), "active_member_ids": []any{}}, account)
	repo.summaryFailure = errors.New("database offline")
	require.Equal(t, false, observe()["available"])
}
