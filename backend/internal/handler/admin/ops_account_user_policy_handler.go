package admin

import (
	"encoding/json"
	"net/http"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func (h *OpsHandler) GetAccountUserPolicy(c *gin.Context) {
	accountID, page, pageSize, ok := h.accountUserPageParams(c)
	if !ok {
		return
	}
	result, err := h.accountUserPauses.PolicyPage(c.Request.Context(), accountID, page, pageSize)
	if response.ErrorFrom(c, err) {
		return
	}
	response.Success(c, result)
}

type accountUserPolicyRequest struct {
	AccountID        int64  `json:"account_id"`
	ExpectedRevision *int64 `json:"expected_revision"`
}

func (h *OpsHandler) decodeAccountUserPolicy(c *gin.Context, request any) (int64, bool) {
	adminID, ok := h.accountUserPauseAdmin(c)
	if !ok {
		return 0, false
	}
	if c.Request.URL.RawQuery != "" {
		accountUserPauseInvalid(c)
		return 0, false
	}
	return adminID, decodeDispatchRequest(c, request)
}

func (h *OpsHandler) SetAccountUserPolicyMode(c *gin.Context) {
	var request struct {
		accountUserPolicyRequest
		Mode string `json:"mode"`
	}
	adminID, ok := h.decodeAccountUserPolicy(c, &request)
	if !ok {
		return
	}
	h.applyAccountUserPolicy(c, request.accountUserPolicyRequest, service.AccountUserPolicyChange{
		AdminID: adminID, Action: "mode", Mode: request.Mode,
	}, "")
}

func (h *OpsHandler) AddAccountUserPolicyMember(c *gin.Context) {
	var request struct {
		accountUserPolicyRequest
		ExpectedMode string          `json:"expected_mode"`
		UserID       json.RawMessage `json:"user_id"`
		Email        json.RawMessage `json:"email"`
	}
	adminID, ok := h.decodeAccountUserPolicy(c, &request)
	if !ok {
		return
	}
	userID, email, valid := accountUserIdentity(request.UserID, request.Email)
	if !valid {
		accountUserPauseInvalid(c)
		return
	}
	h.applyAccountUserPolicy(c, request.accountUserPolicyRequest, service.AccountUserPolicyChange{
		AdminID: adminID, Action: "add", ExpectedMode: request.ExpectedMode, UserID: userID,
	}, email)
}

func (h *OpsHandler) RemoveAccountUserPolicyMember(c *gin.Context) {
	var request struct {
		accountUserPolicyRequest
		ExpectedMode string `json:"expected_mode"`
		UserID       int64  `json:"user_id"`
	}
	adminID, ok := h.decodeAccountUserPolicy(c, &request)
	if !ok {
		return
	}
	h.applyAccountUserPolicy(c, request.accountUserPolicyRequest, service.AccountUserPolicyChange{
		AdminID: adminID, Action: "remove", ExpectedMode: request.ExpectedMode, UserID: request.UserID,
	}, "")
}

func (h *OpsHandler) applyAccountUserPolicy(c *gin.Context, request accountUserPolicyRequest, change service.AccountUserPolicyChange, email string) {
	// 未切换过的账号初始版本为 0，不能把缺失或 null 当作版本 0。
	if request.ExpectedRevision == nil {
		response.ErrorWithDetails(c, http.StatusBadRequest, "缺少名单版本", "INVALID_REQUEST", nil)
		return
	}
	change.AccountID, change.ExpectedRevision = request.AccountID, *request.ExpectedRevision
	result, err := h.accountUserPauses.MutatePolicy(c.Request.Context(), change, email)
	fields := map[string]any{"account_id": change.AccountID, "expected_revision": change.ExpectedRevision}
	if err != nil {
		fields["error_code"] = infraerrors.Reason(err)
		middleware.SetAuditExtra(c, fields)
		response.ErrorFrom(c, err)
		return
	}
	fields["result"], fields["changed"] = "success", result.Changed
	fields["mode"], fields["revision"] = result.Mode, result.Revision
	if change.Action == "mode" {
		fields["previous_mode"], fields["cleared_count"] = result.PreviousMode, result.ClearedCount
	} else {
		fields["user_id"] = result.UserID
	}
	middleware.SetAuditExtra(c, fields)
	response.Success(c, result)
}
