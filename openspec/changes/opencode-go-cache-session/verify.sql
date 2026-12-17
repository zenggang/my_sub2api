-- PostgreSQL 15。默认取截至两分钟前的一个小时，比较时替换为固定、同策略窗口。
-- 以最终用量为分母。读取日志前后各多留 5 分钟，避免边界的异步落库造成漏配。
WITH bounds AS (
    SELECT now() - interval '62 minutes' AS lo, now() - interval '2 minutes' AS hi
), events AS (
    SELECT l.api_key_id, l.account_id, l.extra, l.extra->>'request_id_hash' AS rid,
           count(*) OVER (PARTITION BY l.api_key_id, l.extra->>'request_id_hash') AS copies,
           row_number() OVER (PARTITION BY l.api_key_id, l.extra->>'request_id_hash' ORDER BY l.id) AS rn
    FROM ops_system_logs l CROSS JOIN bounds b
    WHERE l.component = 'gateway.opencode_go_cache' AND l.message = 'opencode_go_cache_usage'
      AND l.created_at >= b.lo - interval '5 minutes' AND l.created_at < b.hi + interval '5 minutes'
), checked AS (
    SELECT u.api_key_id, u.inbound_endpoint AS entry, u.first_token_ms AS ttft,
           u.input_tokens + u.cache_creation_tokens + u.cache_read_tokens AS n, u.cache_read_tokens AS hits,
           e.extra->>'mode' AS mode, e.extra->>'rollout_percent' AS rollout,
           e.extra->>'arm' AS arm, e.extra->>'source' AS source, e.extra->>'reason' AS reason,
           CASE WHEN e.rid IS NULL THEN 'unobserved'
                WHEN e.copies > 1 THEN 'duplicate'
                WHEN e.account_id IS DISTINCT FROM u.account_id
                  OR e.extra->>'cache_read_tokens' IS DISTINCT FROM u.cache_read_tokens::text
                  OR e.extra->>'cache_creation_tokens' IS DISTINCT FROM u.cache_creation_tokens::text
                  OR e.extra->>'input_tokens' IS DISTINCT FROM u.input_tokens::text THEN 'mismatch'
                WHEN e.extra->>'partial' = 'true' OR e.extra->>'client_disconnect' = 'true' THEN 'partial'
                WHEN e.extra->>'billing_status' NOT IN ('applied','simple') THEN 'billing_other'
                ELSE 'matched' END AS status
    FROM usage_logs u JOIN accounts a ON a.id = u.account_id CROSS JOIN bounds b
    LEFT JOIN events e ON e.rn = 1 AND e.api_key_id = u.api_key_id
         AND e.rid = left(encode(sha256(convert_to(u.request_id,'UTF8')),'hex'),32)
    WHERE u.created_at >= b.lo AND u.created_at < b.hi
      AND a.platform = 'opencode_go' AND coalesce(a.credentials->>'account_mode','go') <> 'zen'
      AND u.upstream_endpoint = '/v1/chat/completions'
      AND coalesce(nullif(u.upstream_model,''),u.model) = 'deepseek-v4.1-flash'
), strata AS (
    SELECT *, CASE WHEN n >= 300000 THEN '300k+' WHEN n >= 100000 THEN '100k-300k' ELSE '<100k' END AS size_band
    FROM checked
)
SELECT status, mode, rollout, arm, source, reason, entry, size_band,
       count(*) AS requests, count(DISTINCT api_key_id) AS keys, sum(n) AS input_tokens,
       sum(n-hits) AS missed, round(100.0*sum(hits)/nullif(sum(n),0),2) AS hit_pct,
       count(*) FILTER (WHERE n > 0 AND hits < n*0.1) AS low_hits,
       count(ttft) AS timed, percentile_cont(0.5) WITHIN GROUP (ORDER BY ttft) AS p50_ms,
       percentile_cont(0.95) WITHIN GROUP (ORDER BY ttft) AS p95_ms
FROM strata
GROUP BY status, mode, rollout, arm, source, reason, entry, size_band
ORDER BY status, mode, rollout, entry, size_band, arm, source;

-- 影子校准：仅将显式头作为近似参照，同一进程、同一天、同 Key 和入口内计算。
-- 同一显式头可能被客户端误复用；不能将这些数字当成员工实际会话的精确错误率。
WITH raw_samples AS (
    SELECT api_key_id, count(*) OVER (PARTITION BY api_key_id, extra->>'request_id_hash') AS copies,
           extra->>'epoch' AS epoch, extra->>'inbound_endpoint' AS entry,
           extra->>'candidate' AS candidate, extra->>'actual' AS actual,
           extra->>'anchor' AS anchor, extra->>'tools_fingerprint' AS tools
    FROM ops_system_logs
    WHERE created_at >= now() - interval '62 minutes' AND created_at < now() - interval '2 minutes'
      AND component = 'gateway.opencode_go_cache' AND message = 'opencode_go_cache_usage'
      AND extra->>'mode' = 'shadow' AND extra->>'source' = 'explicit_header'
      AND extra->>'partial' = 'false' AND extra->>'billing_status' IN ('applied','simple')
      AND extra->>'client_disconnect' = 'false' AND extra->>'request_id_hash' <> ''
      AND extra->>'candidate' <> '' AND extra->>'actual' <> ''
), calibration AS (
    SELECT * FROM raw_samples WHERE copies = 1
), per_id AS (
    SELECT api_key_id, epoch, entry, actual, count(DISTINCT candidate) AS variants,
           count(DISTINCT anchor) AS first_questions, count(DISTINCT tools) AS tool_sets
    FROM calibration GROUP BY 1,2,3,4 HAVING count(*) >= 2
), per_candidate AS (
    SELECT api_key_id, epoch, entry, candidate, count(DISTINCT actual) AS ids
    FROM calibration GROUP BY 1,2,3,4
)
SELECT (SELECT count(*) FROM calibration) AS samples,
       (SELECT count(*) FROM per_id) AS repeated_ids,
       (SELECT count(*) FROM per_id WHERE variants > 1) AS possible_splits,
       (SELECT count(*) FROM per_id WHERE variants > 1 AND first_questions = 1 AND tool_sets > 1) AS tools_changed,
       (SELECT count(*) FROM per_candidate) AS candidates,
       (SELECT count(*) FROM per_candidate WHERE ids > 1) AS possible_merges;
