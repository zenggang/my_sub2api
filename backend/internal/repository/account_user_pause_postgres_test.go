package repository

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func newAccountPausePostgres(t *testing.T) (*sql.DB, *sql.DB, string, string) {
	t.Helper()
	dsn := os.Getenv("TEST_ACCOUNT_USER_PAUSE_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_ACCOUNT_USER_PAUSE_DATABASE_URL for isolated PostgreSQL validation")
	}
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Contains(t, []string{"postgres", "postgresql"}, parsed.Scheme)
	admin, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, admin.PingContext(ctx))
	schema := "account_pause_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+pq.QuoteIdentifier(schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, cleanupErr := admin.ExecContext(cleanupCtx, "DROP SCHEMA "+pq.QuoteIdentifier(schema)+" CASCADE")
		require.NoError(t, cleanupErr)
	})
	query := parsed.Query()
	query.Set("search_path", schema)
	query.Set("application_name", schema)
	parsed.RawQuery = query.Encode()
	scopedDSN := parsed.String()
	db, err := sql.Open("postgres", scopedDSN)
	require.NoError(t, err)
	db.SetMaxOpenConns(8)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TABLE users (id BIGINT PRIMARY KEY,email TEXT NOT NULL,username TEXT NOT NULL DEFAULT '',status TEXT NOT NULL DEFAULT 'active',deleted_at TIMESTAMPTZ NULL);
 CREATE TABLE accounts (id BIGINT PRIMARY KEY,platform TEXT NOT NULL,type TEXT NOT NULL DEFAULT 'oauth',deleted_at TIMESTAMPTZ NULL);
 INSERT INTO users(id,email) VALUES(7,'admin@example.com'),(8,'user@example.com'),(9,'other@example.com'),(10,'new@example.com');
 INSERT INTO accounts(id,platform) VALUES(29,'openai'),(30,'openai'),(999,'openai'),(31,'anthropic');`)
	require.NoError(t, err)
	migration, err := os.ReadFile("../../migrations/246_account_user_scheduling_pauses.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	migration, err = os.ReadFile("../../migrations/253_account_user_scheduling_policies.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	return db, admin, scopedDSN, schema
}

func waitAccountPauseRowLock(t *testing.T, observer *sql.DB, schema string) {
	t.Helper()
	// 等待真实 pg_stat_activity 的锁等待证据，不用单次睡眠猜另一个写入是否已经到达账号锁。
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var count int
		err := observer.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity
 WHERE application_name=$1 AND wait_event_type='Lock' AND query LIKE '%FOR NO KEY UPDATE%'`, schema).Scan(&count)
		return err == nil && count > 0
	}, 5*time.Second, 10*time.Millisecond)
}

func TestAccountUserPausePostgresOppositeWritesWaitForAccountLock(t *testing.T) {
	db, observer, _, schema := newAccountPausePostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	repo := NewAccountUserPauseRepository(db)
	for _, uncommittedPause := range []bool{true, false} {
		t.Run(map[bool]string{true: "pause_then_resume", false: "resume_then_pause"}[uncommittedPause], func(t *testing.T) {
			if !uncommittedPause {
				_, err := repo.SetPaused(ctx, 29, 8, 7, true)
				require.NoError(t, err)
			}
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer tx.Rollback()
			var platform string
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT platform FROM accounts WHERE id=29 FOR NO KEY UPDATE`).Scan(&platform))
			if uncommittedPause {
				_, err = tx.ExecContext(ctx, `INSERT INTO account_user_scheduling_pauses(account_id,user_id,created_by_admin_id) VALUES(29,8,7)`)
			} else {
				_, err = tx.ExecContext(ctx, `DELETE FROM account_user_scheduling_pauses WHERE account_id=29 AND user_id=8`)
			}
			require.NoError(t, err)
			type outcome struct {
				result *service.AccountUserPauseResult
				err    error
			}
			completed := make(chan outcome, 1)
			go func() {
				result, writeErr := repo.SetPaused(ctx, 29, 8, 7, !uncommittedPause)
				completed <- outcome{result, writeErr}
			}()
			waitAccountPauseRowLock(t, observer, schema)
			select {
			case premature := <-completed:
				t.Fatalf("opposite write escaped account lock: %+v", premature)
			default:
			}
			require.NoError(t, tx.Commit())
			select {
			case got := <-completed:
				require.NoError(t, got.err)
				require.Equal(t, !uncommittedPause, got.result.Paused)
				require.True(t, got.result.Changed)
				state, readErr := repo.IsPaused(ctx, 29, 8)
				require.NoError(t, readErr)
				require.Equal(t, !uncommittedPause, state)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			_, err = repo.SetPaused(ctx, 29, 8, 7, false)
			require.NoError(t, err)
		})
	}
}

func TestAccountUserPausePostgresPersistenceLifecycleAndIdleSummary(t *testing.T) {
	db, _, dsn, _ := newAccountPausePostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	repo := NewAccountUserPauseRepository(db)
	first, err := repo.SetPaused(ctx, 29, 8, 7, true)
	require.NoError(t, err)
	require.True(t, first.Changed)
	again, err := repo.SetPaused(ctx, 29, 8, 7, true)
	require.NoError(t, err)
	require.False(t, again.Changed)
	require.Equal(t, first.PausedAt, again.PausedAt)
	_, err = db.ExecContext(ctx, `UPDATE users SET email='changed@example.com',status='inactive',deleted_at=NOW() WHERE id=8`)
	require.NoError(t, err)
	page, err := repo.List(ctx, 29, 1, 20)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "changed@example.com", page.Items[0].Email)
	require.True(t, page.Items[0].UserDeleted)
	resumed, err := repo.SetPaused(ctx, 29, 8, 7, false)
	require.NoError(t, err)
	require.True(t, resumed.Changed)
	require.False(t, resumed.Paused)
	_, err = repo.SetPaused(ctx, 29, 8, 7, true)
	require.ErrorIs(t, err, service.ErrUserNotFound)
	_, err = repo.SetPaused(ctx, 31, 9, 7, true)
	require.ErrorIs(t, err, service.ErrAccountUserPausePlatform)
	_, err = repo.SetPaused(ctx, 999, 9, 7, true)
	require.NoError(t, err)
	// 新连接与新仓储必须从持久库恢复，不依赖原服务或进程内名单。
	reconnected, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer reconnected.Close()
	freshRepo := NewAccountUserPauseRepository(reconnected)
	paused, err := freshRepo.IsPaused(ctx, 999, 9)
	require.NoError(t, err)
	require.True(t, paused)
	ids, err := freshRepo.PausedAccountIDs(ctx, 9)
	require.NoError(t, err)
	require.Contains(t, ids, int64(999))
	ids, err = freshRepo.PausedAccountIDs(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, ids)
	summary, err := freshRepo.Summary(ctx, []service.AccountUserPausePair{{AccountID: 29, UserID: 8}})
	require.NoError(t, err)
	require.Equal(t, int64(1), summary.Counts[999])
	require.Empty(t, summary.ActivePausedUsers)
	_, err = db.ExecContext(ctx, `UPDATE accounts SET deleted_at=NOW() WHERE id=999`)
	require.NoError(t, err)
	summary, err = freshRepo.Summary(ctx, nil)
	require.NoError(t, err)
	require.NotContains(t, summary.Counts, int64(999))
	resumed, err = repo.SetPaused(ctx, 999, 9, 7, false)
	require.NoError(t, err)
	require.True(t, resumed.Changed)
	_, err = repo.SetPaused(ctx, 30, 9, 7, true)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM users WHERE id=7`)
	require.NoError(t, err)
	paused, err = repo.IsPaused(ctx, 30, 9)
	require.NoError(t, err)
	require.True(t, paused)
	var actor sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT created_by_admin_id FROM account_user_scheduling_pauses WHERE account_id=30 AND user_id=9`).Scan(&actor))
	require.False(t, actor.Valid)
	_, err = db.ExecContext(ctx, `DELETE FROM users WHERE id=9`)
	require.NoError(t, err)
	paused, err = repo.IsPaused(ctx, 30, 9)
	require.NoError(t, err)
	require.False(t, paused)
	resumed, err = repo.SetPaused(ctx, 123456, 9, 7, false)
	require.NoError(t, err)
	require.False(t, resumed.Changed)
}

func TestAccountUserPolicyPostgresSwitchAndExclusions(t *testing.T) {
	db, _, _, _ := newAccountPausePostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	legacy := NewAccountUserPauseRepository(db)
	repo := legacy.(service.AccountUserPolicyRepository)
	// 模拟升级前已有两页暂停记录，另一账号的暂停不能随模式切换被清空。
	_, err := db.ExecContext(ctx, `INSERT INTO account_user_scheduling_pauses(account_id,user_id) VALUES(29,8),(29,10),(30,9)`)
	require.NoError(t, err)
	decision := func(userID int64, want string) {
		t.Helper()
		batch, err := legacy.PausedAccountIDs(ctx, userID)
		require.NoError(t, err)
		_, excluded := batch[29]
		require.Equal(t, want != "", excluded)
		_, excludedOn30 := batch[30]
		require.Equal(t, userID == 9, excludedOn30)
		reason, err := repo.ExclusionReason(ctx, 29, userID)
		require.NoError(t, err)
		require.Equal(t, want, reason)
	}
	list, err := repo.PolicyPage(ctx, 29, 1, 1)
	require.NoError(t, err)
	require.Equal(t, service.AccountUserBlacklist, list.Mode)
	require.Zero(t, list.Revision)
	require.Equal(t, int64(2), list.Pages)
	decision(8, service.AccountUserBlacklistedReason)
	decision(9, "")
	switchWhite := service.AccountUserPolicyChange{Action: "mode", Mode: service.AccountUserWhitelist, AccountID: 29, AdminID: 7}
	first, err := repo.MutatePolicy(ctx, switchWhite)
	require.NoError(t, err)
	require.True(t, first.Changed)
	require.Equal(t, int64(2), first.ClearedCount)
	require.Equal(t, int64(1), first.Revision)
	decision(8, service.AccountUserNotWhitelistedReason)
	decision(9, service.AccountUserNotWhitelistedReason)
	summary, err := legacy.Summary(ctx, nil)
	require.NoError(t, err)
	require.False(t, summary.Available)
	require.True(t, summary.Policy.Available)
	require.Equal(t, service.AccountUserPolicyState{Mode: service.AccountUserWhitelist, Revision: 1, ActiveMemberIDs: []int64{}}, summary.Policy.Accounts[29])
	require.Equal(t, int64(1), summary.Policy.Accounts[30].MemberCount)
	require.Contains(t, summary.Policy.Accounts, int64(999))
	require.NotContains(t, summary.Policy.Accounts, int64(31))
	_, err = legacy.List(ctx, 29, 1, 20)
	require.ErrorIs(t, err, service.ErrAccountUserPolicyChanged)
	_, err = legacy.SetPaused(ctx, 29, 8, 7, true)
	require.ErrorIs(t, err, service.ErrAccountUserPolicyChanged)

	add := service.AccountUserPolicyChange{Action: "add", ExpectedMode: service.AccountUserWhitelist, ExpectedRevision: 1, AccountID: 29, UserID: 9, AdminID: 7}
	member, err := repo.MutatePolicy(ctx, add)
	require.NoError(t, err)
	require.True(t, member.IsMember)
	require.Equal(t, int64(2), member.Revision)
	decision(8, service.AccountUserNotWhitelistedReason)
	decision(9, "")
	summary, err = legacy.Summary(ctx, []service.AccountUserPausePair{{AccountID: 29, UserID: 9}, {AccountID: 29, UserID: 9}, {AccountID: 29, UserID: 8}})
	require.NoError(t, err)
	require.Equal(t, []int64{9}, summary.Policy.Accounts[29].ActiveMemberIDs)
	require.Equal(t, int64(1), summary.Policy.Accounts[29].MemberCount)
	_, err = repo.MutatePolicy(ctx, switchWhite)
	require.ErrorIs(t, err, service.ErrAccountUserPolicyChanged)
	switchWhite.ExpectedRevision = 2
	same, err := repo.MutatePolicy(ctx, switchWhite)
	require.NoError(t, err)
	require.False(t, same.Changed)
	require.Equal(t, int64(1), same.Total)
	require.Equal(t, int64(2), same.Revision)
	// 移出最后一人后仍为白名单。
	remove := add
	remove.ExpectedRevision, remove.Action = 2, "remove"
	empty, err := repo.MutatePolicy(ctx, remove)
	require.NoError(t, err)
	require.Zero(t, empty.Total)
	require.Equal(t, service.AccountUserWhitelist, empty.Mode)
	decision(9, service.AccountUserNotWhitelistedReason)
	add.ExpectedRevision = empty.Revision
	member, err = repo.MutatePolicy(ctx, add)
	require.NoError(t, err)
	black := service.AccountUserPolicyChange{Action: "mode", Mode: service.AccountUserBlacklist, ExpectedRevision: member.Revision, AccountID: 29, AdminID: 7}
	changed, err := repo.MutatePolicy(ctx, black)
	require.NoError(t, err)
	require.Equal(t, int64(1), changed.ClearedCount)
	require.Zero(t, changed.Total)
	decision(8, "")
	decision(9, "")
	_, err = legacy.SetPaused(ctx, 29, 9, 7, false)
	require.ErrorIs(t, err, service.ErrAccountUserPolicyChanged)
}

func TestAccountUserPolicyPostgresStaleSwitchAndRollback(t *testing.T) {
	db, observer, _, schema := newAccountPausePostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	legacy := NewAccountUserPauseRepository(db)
	repo := legacy.(service.AccountUserPolicyRepository)
	_, err := db.ExecContext(ctx, `UPDATE accounts SET type='setup-token' WHERE id=29; UPDATE accounts SET type='apikey' WHERE id=30`)
	require.NoError(t, err)
	change := service.AccountUserPolicyChange{Action: "mode", Mode: service.AccountUserWhitelist, AccountID: 30, AdminID: 7}
	_, err = repo.MutatePolicy(ctx, change)
	require.ErrorIs(t, err, service.ErrAccountUserPolicyUnsupported)
	change.AccountID = 29
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `SELECT id FROM accounts WHERE id=29 FOR NO KEY UPDATE;
 INSERT INTO account_user_scheduling_pauses(account_id,user_id) VALUES(29,8);
 INSERT INTO account_user_scheduling_policies(account_id,mode,revision) VALUES(29,'blacklist',1)`)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := repo.MutatePolicy(ctx, change)
		done <- err
	}()
	waitAccountPauseRowLock(t, observer, schema)
	require.NoError(t, tx.Commit())
	require.ErrorIs(t, <-done, service.ErrAccountUserPolicyChanged)
	// 清空后的策略更新若违反管理员外键，整个事务都应回滚。
	change.ExpectedRevision, change.AdminID = 1, 123456
	_, err = repo.MutatePolicy(ctx, change)
	var pgErr *pq.Error
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, pq.ErrorCode("23503"), pgErr.Code)
	page, err := repo.PolicyPage(ctx, 29, 1, 20)
	require.NoError(t, err)
	require.Equal(t, service.AccountUserBlacklist, page.Mode)
	require.Equal(t, int64(1), page.Revision)
	require.Len(t, page.Items, 1)
	require.Equal(t, int64(8), page.Items[0].UserID)
	change.AdminID = 7
	_, err = repo.MutatePolicy(ctx, change)
	require.NoError(t, err)
}
