-- 没有策略行的账号沿用黑名单、版本 0。成员继续存于 246 的关系表，空白名单也必须保留策略行。
CREATE TABLE IF NOT EXISTS account_user_scheduling_policies (
    account_id BIGINT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    mode TEXT NOT NULL CHECK (mode IN ('blacklist', 'whitelist')),
    revision BIGINT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_by_admin_id BIGINT NULL REFERENCES users(id) ON DELETE SET NULL,
    last_switched_at TIMESTAMPTZ NULL
);
