package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type accountUserPauseRepository struct{ db *sql.DB }

func NewAccountUserPauseRepository(db *sql.DB) service.AccountUserPauseRepository {
	if db == nil {
		return nil
	}
	return &accountUserPauseRepository{db: db}
}

func (r *accountUserPauseRepository) PausedAccountIDs(ctx context.Context, userID int64) (map[int64]struct{}, error) {
	// 246 的表名保留兼容，行只代表成员。白名单分支从策略行反查，零成员的账号也必须排除。
	rows, err := r.db.QueryContext(ctx, `SELECT p.account_id FROM account_user_scheduling_pauses p
 JOIN accounts a ON a.id=p.account_id AND a.deleted_at IS NULL AND a.platform='openai'
 LEFT JOIN account_user_scheduling_policies policy ON policy.account_id=p.account_id
 WHERE p.user_id=$1 AND COALESCE(policy.mode,'blacklist')='blacklist'
 UNION ALL
 SELECT policy.account_id FROM account_user_scheduling_policies policy
 JOIN accounts a ON a.id=policy.account_id AND a.deleted_at IS NULL AND a.platform='openai'
 WHERE policy.mode='whitelist' AND NOT EXISTS (
   SELECT 1 FROM account_user_scheduling_pauses p WHERE p.account_id=policy.account_id AND p.user_id=$1
 )`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result[id] = struct{}{}
	}
	return result, rows.Err()
}

func (r *accountUserPauseRepository) IsPaused(ctx context.Context, accountID, userID int64) (bool, error) {
	reason, err := r.ExclusionReason(ctx, accountID, userID)
	return reason != "", err
}

func (r *accountUserPauseRepository) ExclusionReason(ctx context.Context, accountID, userID int64) (string, error) {
	var member, whitelist bool
	// 模式与成员必须来自同一快照，避免切换时按旧模式解释新名单。
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_user_scheduling_pauses
 WHERE account_id=$1 AND user_id=$2),EXISTS(SELECT 1 FROM account_user_scheduling_policies
 WHERE account_id=$1 AND mode='whitelist')`, accountID, userID).Scan(&member, &whitelist)
	if err != nil {
		return "", err
	}
	if whitelist && !member {
		return service.AccountUserNotWhitelistedReason, nil
	}
	if !whitelist && member {
		return service.AccountUserBlacklistedReason, nil
	}
	return "", nil
}

func (r *accountUserPauseRepository) List(ctx context.Context, accountID int64, page, pageSize int) (*service.AccountUserPausePage, error) {
	list, err := r.PolicyPage(ctx, accountID, page, pageSize)
	if err != nil {
		return nil, err
	}
	if list.Mode != service.AccountUserBlacklist {
		return nil, service.ErrAccountUserPolicyChanged
	}
	result := &service.AccountUserPausePage{
		AccountID: accountID, Scope: list.Scope, Page: page, PageSize: pageSize, Pages: list.Pages,
		Total: list.Total, Items: make([]service.AccountUserPauseEntry, 0, len(list.Items)),
	}
	for _, item := range list.Items {
		result.Items = append(result.Items, service.AccountUserPauseEntry{
			UserID: item.UserID, Email: item.Email, Username: item.Username,
			UserStatus: item.UserStatus, UserDeleted: item.UserDeleted, PausedAt: item.AddedAt,
		})
	}
	return result, nil
}

func (r *accountUserPauseRepository) PolicyPage(ctx context.Context, accountID int64, page, pageSize int) (*service.AccountUserPolicyPage, error) {
	// 分页为空仍要返回模式和总数；一次只读快照避免管理员确认时看到新版本配旧名单。
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result := &service.AccountUserPolicyPage{
		AccountID: accountID, Scope: service.AccountUserPauseScope, Page: page, PageSize: pageSize,
		Items: []service.AccountUserPolicyEntry{},
	}
	var platform string
	err = tx.QueryRowContext(ctx, `SELECT a.platform,COALESCE(policy.mode,'blacklist'),COALESCE(policy.revision,0),
 (SELECT COUNT(*) FROM account_user_scheduling_pauses WHERE account_id=$1)
 FROM accounts a LEFT JOIN account_user_scheduling_policies policy ON policy.account_id=a.id
 WHERE a.id=$1`, accountID).Scan(&platform, &result.Mode, &result.Revision, &result.Total)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrAccountNotFound
	}
	if err != nil {
		return nil, err
	}
	if platform != service.PlatformOpenAI {
		return nil, service.ErrAccountUserPausePlatform
	}
	result.Pages = (result.Total + int64(pageSize) - 1) / int64(pageSize)
	// 以规则为主读取用户展示信息，软删除与停用用户不能被默认查询过滤后失去清理入口。
	rows, err := tx.QueryContext(ctx, `SELECT p.user_id,COALESCE(u.email,''),COALESCE(u.username,''),COALESCE(u.status,''),
 (u.id IS NULL OR u.deleted_at IS NOT NULL),p.created_at
 FROM account_user_scheduling_pauses p LEFT JOIN users u ON u.id=p.user_id
 WHERE p.account_id=$1 ORDER BY p.created_at DESC,p.user_id ASC LIMIT $2 OFFSET $3`, accountID, pageSize, int64(page-1)*int64(pageSize))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item service.AccountUserPolicyEntry
		if err := rows.Scan(&item.UserID, &item.Email, &item.Username, &item.UserStatus, &item.UserDeleted, &item.AddedAt); err != nil {
			return nil, err
		}
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func (r *accountUserPauseRepository) SetPaused(ctx context.Context, accountID, userID, adminID int64, paused bool) (*service.AccountUserPauseResult, error) {
	change := service.AccountUserPolicyChange{AccountID: accountID, UserID: userID, AdminID: adminID, Action: "remove"}
	if paused {
		change.Action = "add"
	}
	legacy := &service.AccountUserPauseResult{AccountID: accountID, UserID: userID, Scope: service.AccountUserPauseScope}
	result, err := r.mutatePolicy(ctx, change, legacy)
	if err != nil {
		return nil, err
	}
	legacy.Paused, legacy.Changed, legacy.PausedCount = result.IsMember, result.Changed, result.Total
	return legacy, nil
}

func (r *accountUserPauseRepository) MutatePolicy(ctx context.Context, change service.AccountUserPolicyChange) (*service.AccountUserPolicyResult, error) {
	return r.mutatePolicy(ctx, change, nil)
}

func (r *accountUserPauseRepository) mutatePolicy(ctx context.Context, change service.AccountUserPolicyChange, legacy *service.AccountUserPauseResult) (*service.AccountUserPolicyResult, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	accountID := change.AccountID
	result := &service.AccountUserPolicyResult{
		AccountID: accountID, UserID: change.UserID, Scope: service.AccountUserPauseScope,
		Mode: service.AccountUserBlacklist,
	}
	var platform, accountType string
	var deleted sql.NullTime
	// 空名单也先锁账号行。策略必须在拿锁后另发语句读取，否则锁等待期间提交的新版本可能不可见。
	err = tx.QueryRowContext(ctx, `SELECT platform,type,deleted_at FROM accounts WHERE id=$1 FOR NO KEY UPDATE`, accountID).Scan(&platform, &accountType, &deleted)
	if errors.Is(err, sql.ErrNoRows) && legacy != nil && change.Action == "remove" {
		if err := tx.Commit(); err != nil {
			return nil, service.ErrAccountUserPauseResultUnknown.WithCause(err)
		}
		return result, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrAccountNotFound
	}
	if err != nil {
		return nil, err
	}
	if deleted.Valid && change.Action != "remove" {
		return nil, service.ErrAccountNotFound
	}
	if platform != service.PlatformOpenAI && !(legacy != nil && change.Action == "remove") {
		return nil, service.ErrAccountUserPausePlatform
	}

	var switched bool
	err = tx.QueryRowContext(ctx, `SELECT mode,revision,last_switched_at IS NOT NULL
 FROM account_user_scheduling_policies WHERE account_id=$1`, accountID).Scan(&result.Mode, &result.Revision, &switched)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if legacy != nil {
		// 旧页面没有版本，曾切换过的账号即使回到黑名单也不能重放旧写入。
		if switched || result.Mode != service.AccountUserBlacklist {
			return nil, service.ErrAccountUserPolicyChanged
		}
	} else if change.ExpectedRevision != result.Revision || (change.Action != "mode" && change.ExpectedMode != result.Mode) {
		return nil, service.ErrAccountUserPolicyChanged
	}

	switch change.Action {
	case "mode":
		result.PreviousMode = result.Mode
		if change.Mode == result.Mode {
			err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_user_scheduling_pauses WHERE account_id=$1`, accountID).Scan(&result.Total)
			if err != nil {
				return nil, err
			}
			break
		}
		if change.Mode == service.AccountUserWhitelist && accountType != service.AccountTypeOAuth && accountType != service.AccountTypeSetupToken {
			return nil, service.ErrAccountUserPolicyUnsupported
		}
		deletion, err := tx.ExecContext(ctx, `DELETE FROM account_user_scheduling_pauses WHERE account_id=$1`, accountID)
		if err != nil {
			return nil, err
		}
		result.ClearedCount, err = deletion.RowsAffected()
		if err != nil {
			return nil, err
		}
		result.Mode, result.Changed = change.Mode, true
	case "add", "remove":
		if err := setPolicyMember(ctx, tx, change, result, legacy); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("unknown account user policy action")
	}
	if result.Changed {
		result.Revision++
		_, err = tx.ExecContext(ctx, `INSERT INTO account_user_scheduling_policies
 (account_id,mode,revision,updated_at,updated_by_admin_id,last_switched_at)
 VALUES ($1,$2,$3,clock_timestamp(),NULLIF($4::bigint,0),CASE WHEN $5 THEN clock_timestamp() END)
 ON CONFLICT (account_id) DO UPDATE SET mode=EXCLUDED.mode,revision=EXCLUDED.revision,
 updated_at=EXCLUDED.updated_at,updated_by_admin_id=EXCLUDED.updated_by_admin_id,
 last_switched_at=COALESCE(EXCLUDED.last_switched_at,account_user_scheduling_policies.last_switched_at)`,
			accountID, result.Mode, result.Revision, change.AdminID, change.Action == "mode")
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, service.ErrAccountUserPauseResultUnknown.WithCause(err)
	}
	return result, nil
}

func setPolicyMember(ctx context.Context, tx *sql.Tx, change service.AccountUserPolicyChange, result *service.AccountUserPolicyResult, legacy *service.AccountUserPauseResult) error {
	accountID, userID := change.AccountID, change.UserID
	var write sql.Result
	var err error
	if change.Action == "add" {
		var userDeleted sql.NullTime
		// 用户软删除会更新非主键列；共享行锁让“用户仍存在”的复核保持到本次提交。
		if err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM users WHERE id=$1 FOR SHARE`, userID).Scan(&userDeleted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return service.ErrUserNotFound
			}
			return err
		}
		if userDeleted.Valid {
			return service.ErrUserNotFound
		}
		write, err = tx.ExecContext(ctx, `INSERT INTO account_user_scheduling_pauses (account_id,user_id,created_at,created_by_admin_id)
 VALUES ($1,$2,clock_timestamp(),NULLIF($3::bigint,0)) ON CONFLICT (account_id,user_id) DO NOTHING`, accountID, userID, change.AdminID)
	} else {
		write, err = tx.ExecContext(ctx, `DELETE FROM account_user_scheduling_pauses WHERE account_id=$1 AND user_id=$2`, accountID, userID)
	}
	if err != nil {
		return err
	}
	affected, err := write.RowsAffected()
	if err != nil {
		return err
	}
	result.Changed = affected > 0
	var addedAt sql.NullTime
	var email string
	// 在锁内用同一语句回读组合与计数，不借分页列表猜测操作结果。
	err = tx.QueryRowContext(ctx, `SELECT p.created_at,COALESCE(u.email,''),
 (SELECT COUNT(*) FROM account_user_scheduling_pauses WHERE account_id=$1)
 FROM (SELECT 1) seed LEFT JOIN account_user_scheduling_pauses p ON p.account_id=$1 AND p.user_id=$2
 LEFT JOIN users u ON u.id=$2`, accountID, userID).Scan(&addedAt, &email, &result.Total)
	if err != nil {
		return err
	}
	result.IsMember = addedAt.Valid
	if legacy != nil {
		legacy.Email = email
		if addedAt.Valid {
			t := addedAt.Time.UTC()
			legacy.PausedAt = &t
		}
	}
	return nil
}

func (r *accountUserPauseRepository) Summary(ctx context.Context, pairs []service.AccountUserPausePair) (*service.AccountUserPauseSummary, error) {
	policy := &service.AccountUserPolicySummary{
		Available: true, Scope: service.AccountUserPauseScope, Accounts: map[int64]service.AccountUserPolicyState{},
	}
	result := &service.AccountUserPauseSummary{
		Available: true, Policy: policy, Counts: map[int64]int64{}, ActivePausedUsers: map[int64][]int64{},
	}
	accountIDs, userIDs := make([]int64, 0, len(pairs)), make([]int64, 0, len(pairs))
	for _, pair := range pairs {
		if pair.AccountID > 0 && pair.UserID > 0 {
			accountIDs, userIDs = append(accountIDs, pair.AccountID), append(userIDs, pair.UserID)
		}
	}
	// 账号为主表，空闲账号和零成员白名单也有明确模式。活跃组合先去重，避免放大总人数。
	rows, err := r.db.QueryContext(ctx, `SELECT a.id,COALESCE(policy.mode,'blacklist'),COALESCE(policy.revision,0),
 COUNT(p.user_id),COALESCE(array_agg(p.user_id ORDER BY p.user_id) FILTER (WHERE active.user_id IS NOT NULL),'{}'::bigint[])
 FROM accounts a LEFT JOIN account_user_scheduling_policies policy ON policy.account_id=a.id
 LEFT JOIN account_user_scheduling_pauses p ON p.account_id=a.id
 LEFT JOIN (SELECT DISTINCT account_id,user_id FROM unnest($1::bigint[],$2::bigint[]) requested(account_id,user_id)) active
 ON active.account_id=p.account_id AND active.user_id=p.user_id
 WHERE a.deleted_at IS NULL AND a.platform='openai'
 GROUP BY a.id,policy.mode,policy.revision`, pq.Array(accountIDs), pq.Array(userIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var accountID int64
		var state service.AccountUserPolicyState
		if err := rows.Scan(&accountID, &state.Mode, &state.Revision, &state.MemberCount, pq.Array(&state.ActiveMemberIDs)); err != nil {
			return nil, err
		}
		policy.Accounts[accountID] = state
		if state.Mode == service.AccountUserWhitelist {
			// 旧摘要只支持一个全局 available 标记，不能把允许的用户误报为暂停。
			result.Available = false
		} else {
			if state.MemberCount > 0 {
				result.Counts[accountID] = state.MemberCount
			}
			if len(state.ActiveMemberIDs) > 0 {
				result.ActivePausedUsers[accountID] = state.ActiveMemberIDs
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !result.Available {
		result.Counts, result.ActivePausedUsers = nil, nil
	}
	return result, nil
}

var _ service.AccountUserPauseRepository = (*accountUserPauseRepository)(nil)
var _ service.AccountUserPolicyRepository = (*accountUserPauseRepository)(nil)
