package service

import (
	"context"
	"net/http"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	AccountUserBlacklist            = "blacklist"
	AccountUserWhitelist            = "whitelist"
	AccountUserBlacklistedReason    = "user_account_paused"
	AccountUserNotWhitelistedReason = "user_not_in_account_whitelist"
)

var (
	ErrAccountUserPolicyChanged     = infraerrors.Conflict("POLICY_CHANGED", "名单已变化，请刷新后重新确认")
	ErrAccountUserPolicyUnsupported = infraerrors.New(http.StatusUnprocessableEntity, "ACCOUNT_TYPE_UNSUPPORTED", "仅 OpenAI 订阅账号可开启白名单")
)

type AccountUserPolicyChange struct {
	AccountID        int64
	AdminID          int64
	Action           string
	Mode             string
	ExpectedMode     string
	ExpectedRevision int64
	UserID           int64
}

type AccountUserPolicyEntry struct {
	UserID      int64     `json:"user_id"`
	Email       string    `json:"email"`
	Username    string    `json:"username"`
	UserStatus  string    `json:"user_status"`
	UserDeleted bool      `json:"user_deleted"`
	AddedAt     time.Time `json:"added_at"`
}

type AccountUserPolicyPage struct {
	AccountID int64                    `json:"account_id"`
	Scope     string                   `json:"scope"`
	Mode      string                   `json:"mode"`
	Revision  int64                    `json:"revision"`
	Items     []AccountUserPolicyEntry `json:"items"`
	Total     int64                    `json:"total"`
	Page      int                      `json:"page"`
	PageSize  int                      `json:"page_size"`
	Pages     int64                    `json:"pages"`
}

type AccountUserPolicyResult struct {
	AccountID    int64  `json:"account_id"`
	Scope        string `json:"scope"`
	Mode         string `json:"mode"`
	PreviousMode string `json:"previous_mode,omitempty"`
	Revision     int64  `json:"revision"`
	UserID       int64  `json:"user_id,omitempty"`
	IsMember     bool   `json:"is_member"`
	Changed      bool   `json:"changed"`
	ClearedCount int64  `json:"cleared_count"`
	Total        int64  `json:"total"`
}

type AccountUserPolicyState struct {
	Mode            string  `json:"mode"`
	Revision        int64   `json:"revision"`
	MemberCount     int64   `json:"member_count"`
	ActiveMemberIDs []int64 `json:"active_member_ids"`
}

type AccountUserPolicySummary struct {
	Available bool                             `json:"available"`
	Scope     string                           `json:"scope"`
	Accounts  map[int64]AccountUserPolicyState `json:"accounts"`
}

type AccountUserPolicyRepository interface {
	PolicyPage(ctx context.Context, accountID int64, page, pageSize int) (*AccountUserPolicyPage, error)
	MutatePolicy(ctx context.Context, change AccountUserPolicyChange) (*AccountUserPolicyResult, error)
	ExclusionReason(ctx context.Context, accountID, userID int64) (string, error)
}

func (s *AccountUserPauseService) policyRepository() AccountUserPolicyRepository {
	if s == nil {
		return nil
	}
	repo, _ := s.repo.(AccountUserPolicyRepository)
	return repo
}

func (s *AccountUserPauseService) PolicyPage(ctx context.Context, accountID int64, page, pageSize int) (*AccountUserPolicyPage, error) {
	repo := s.policyRepository()
	if repo == nil {
		return nil, ErrAccountUserPauseUnavailable
	}
	if invalidAccountUserPage(accountID, page, pageSize) {
		return nil, accountUserPauseInvalid()
	}
	result, err := repo.PolicyPage(ctx, accountID, page, pageSize)
	if err != nil {
		return nil, accountUserPauseError(err)
	}
	if result == nil {
		return nil, ErrAccountUserPauseUnavailable
	}
	result.Scope = AccountUserPauseScope
	return result, nil
}

func validAccountUserMode(mode string) bool {
	return mode == AccountUserBlacklist || mode == AccountUserWhitelist
}

func (s *AccountUserPauseService) MutatePolicy(ctx context.Context, change AccountUserPolicyChange, email string) (*AccountUserPolicyResult, error) {
	repo := s.policyRepository()
	if repo == nil {
		return nil, ErrAccountUserPauseUnavailable
	}
	if change.AccountID <= 0 || change.AdminID <= 0 || change.ExpectedRevision < 0 {
		return nil, accountUserPauseInvalid()
	}
	switch change.Action {
	case "mode":
		if !validAccountUserMode(change.Mode) || change.UserID != 0 || email != "" || change.ExpectedMode != "" {
			return nil, accountUserPauseInvalid()
		}
	case "add", "remove":
		if !validAccountUserMode(change.ExpectedMode) || change.Mode != "" {
			return nil, accountUserPauseInvalid()
		}
		if change.Action == "add" {
			id, err := s.resolveAccountUserID(ctx, change.UserID, email)
			if err != nil {
				return nil, err
			}
			change.UserID = id
		} else if change.UserID <= 0 || email != "" {
			// 已停用或软删的历史成员仍可直接按 ID 移除。
			return nil, accountUserPauseInvalid()
		}
	default:
		return nil, accountUserPauseInvalid()
	}
	result, err := repo.MutatePolicy(ctx, change)
	if err != nil {
		return nil, accountUserPauseError(err)
	}
	if result == nil {
		return nil, ErrAccountUserPauseUnavailable
	}
	result.Scope = AccountUserPauseScope
	return result, nil
}

// ExclusionReason 供人工调号区分黑名单命中与白名单未命中。只实现旧暂停接口的仓储仍按其有效拒绝结果处理。
func (s *AccountUserPauseService) ExclusionReason(ctx context.Context, accountID, userID int64) (string, error) {
	if accountID <= 0 || userID <= 0 {
		return "", accountUserPauseInvalid()
	}
	if repo := s.policyRepository(); repo != nil {
		reason, err := repo.ExclusionReason(ctx, accountID, userID)
		return reason, accountUserPauseError(err)
	}
	paused, err := s.IsPaused(ctx, accountID, userID)
	if err != nil || !paused {
		return "", err
	}
	return AccountUserBlacklistedReason, nil
}
