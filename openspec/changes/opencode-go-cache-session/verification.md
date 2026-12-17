# OpenCode Go 会话缓存实验的运行与复核

## 控制

使用已有管理权限访问 `GET /api/v1/admin/settings/opencode-go-cache` 回读持久化设置。相同地址的 PUT 完整替换设置，返回标准响应的 data。模式仅接受小写 off、shadow 和 active。rollout_percent 为整数，省略按 0 处理。下表是示例，无需调整客户端。

| 操作 | PUT 请求体 | 预期结果 |
|---|---|---|
| 恢复原行为 | `{"mode":"off","rollout_percent":0}` | 不计算候选、不生成实验事件 |
| 影子观察 | `{"mode":"shadow","rollout_percent":0}` | 计算候选，仍发送原有合法标识或随机 UUID |
| 小流量试验 | `{"mode":"active","rollout_percent":5}` | 仅合格候选的 0 至 4 号桶发送派生值 |
| 同期比较 | `{"mode":"active","rollout_percent":50}` | 0 至 49 号桶处理，50 至 99 号桶对照 |

写入成功后当前进程立即更新。其他进程通常在 5 秒缓存到期后的首次目标调用刷新。读取超时预算 250 毫秒，运行时读取错误或配置无效时使用 off，管理员查询会显示真实错误。切换期间正在运行的请求保留原决定，异步计量可能晚到。回退不清空 Redis，不重启或重绑账号。

## 可观测性

- 仅有可计量结果时产生 INFO 事件 `opencode_go_cache_usage`。组件为 `gateway.opencode_go_cache`。既有运维日志接收器对该组件与事件精确放行，按现有清理策略保留。启用前核对日志级别、采样和接收器健康。队列满、日志采样或写库失败都会丢事件，使用量表核对覆盖，不能只按日志计数。不会打开全量访问日志。
- `arm` 取 existing（有合法值）、ineligible（缺 Key ID、无文本首问或解析失败）、shadow（可派生但不发送）、control（仍随机）、treatment（派生生效）。`source` 标明实际来源，分别为 explicit_header、prompt_cache_key、metadata、account_override、random_uuid 或 content_derived。正文键和头冲突沿用原优先级。active 不对已有值重复推断。
- 对照时区分 `epoch`、Key 和入口。实际标识 actual、主候选 candidate、仅首问参照 anchor、影子工具集 tools_fingerprint 是带进程密钥的短期指纹，按 UTC 日切分。原值和完整内容摘要不写日志。工具或系统变化和首问变化需要分别分析。相同首问、相同模板的新任务无法仅凭正文区分，不得把候选指纹当真实会话。
- 分桶基于候选 UUID，不依赖观测盐。只要有效前缀不变，追加问答、换同模型 Go 账号或重启不改变桶。压缩、模型切换、工具变化可能改变候选，统计时单列。修改比例会改变部分桶的处理方式，要分窗口看。
- 用量关联使用 API Key 的数字 ID 和最终记账请求 ID 的 SHA-256 前 16 字节十六进制串。日志不包含原始会话或凭据。重试只将对应尝试的信息随转发结果送到计量。转发失败且无用量的请求要另看运维错误，不能纳入命中率分母。

## 核查步骤

1. 授权发布后先回读 off，核对现有会话提示保持不变。切到 shadow，观察一个完整业务窗口，确认实验事件中 treatment 为零。对无提示请求核算可派生输入和未命中量。若有头样本太少，误拆分与误合并保持未知。
2. 在 PostgreSQL 运行 [verify.sql](verify.sql)，默认覆盖截至两分钟前的一个小时。第一条按实际账单检查事件缺失、重复、数值不一致、部分返回、计费异常。比较时仅用 matched，无观测和异常占比要保留。第二条单独用有显式头的影子事件作校准。客户端可能复用同一 ID，校准结果只能提示风险。
3. 获准灰度后按相同入口、长度、客户端和时间段比较。先看 30 万输入以上的每百万输入未命中量、首 token 中位数、P95 与超时，再看全量读率。用多个独立 Key 复核并去掉最大贡献者重算。只有受益跨用户和高峰复现，且失败、限流和资源无明显回退时再扩大。不要拿合成探针代替员工真实收益。
4. 发现影响已有会话、跨 Key 混用或非目标上游变化时切 off。确认新请求不再产生实验事件，保留对回退前在途请求的核对。

## 本地验证

使用仓库指定的 Go 工具链，在 backend 目录运行以下定向检查。无需接入真实推理服务。

```bash
go test -mod=readonly -tags=unit -count=1 -run '^Test(OpenCodeGoCache|ApplyOpenCodeSessionHeader|OpenCodeSession|OpenCodeUpstreamUserAgent|RememberOpenCode|OpenAIChatSessionID|DeriveOpenAIContentSessionSeed|DeriveOpenAIBodySessionHashes|ForwardResponses_ChatFallbackSession|OpenAIGatewayServiceRecordUsage_(BillingErrorWritesUnsettledUsageLog|SimpleModeSkipsBillingAfterPersist)|ScopedAdminRegisteredRoutesEnforceDefaultDenyAndAccountScope|OpsSystemLogSink_ShouldIndex|ForwardAsAnthropic_ForceChatCompletions|ResolveGrokCacheIdentity|ForwardChatCompletions.*Session|ForwardAsChatCompletions.*Session|ForwardAsAnthropic.*Session)' ./internal/service ./internal/handler/admin ./internal/server/routes
go test -mod=readonly -tags=unit -run '^$' -bench '^BenchmarkOpenCodeGoCacheCandidate$' -benchmem ./internal/service
```
