# 主项目开发文档：XFeedSystem 接入异步 AI 内容处理 Workflow

> [!NOTE]
> **项目定位**：C 端高并发内容社区后端主项目（Go 栈）。核心目标是**展现扎实的 Go 后端工程底座**，并把慢、贵、不稳定的大模型 API 当作“不可靠 RPC”安全合理地嵌入异步业务流水线中完成数据处理。

---

## 1. 改造目标与核心链路

在原有 `XFeedSystem`（Go + Gin + GORM + MySQL + Redis Streams + Meilisearch）的异步 Worker 架构基础上，嵌入一条**确定性异步 AI 内容处理 Workflow（固定 DAG）**，聚焦“内容发布 → 异步 AI 流水线 → 搜索与 Feed 分发”单一闭环，解决三大工程问题：

1. **主链路零阻塞**：大模型调用耗时 2~8 秒，绝不能放在同步发帖接口中；复用现有 `MySQL 事务 Outbox + Redis Streams` 将 AI 彻底异步化，保证发帖接口低延迟。
2. **冷启动分发增强**：新发笔记无点赞/评论数据时推荐流难以排序；由 AI 自动提取结构化话题标签、摘要与初始质量分，赋能 Meilisearch 搜索与推荐流 Redis ZSET 冷启动打分。
3. **不稳定依赖治理**：针对 LLM API 的高延迟、RPM/TPM 限流、偶发超时、JSON 输出漂移及按 Token 计费痛点，构建限流、熔断、重试、去重幂等、分级路由与降级兜底体系。

> [!TIP]
> **为什么这里用 Workflow 而不是 Agent？**
> 社区每一篇笔记发布后都需要经过“敏感词/缓存检查 → 安全审核 → 打标/摘要/打分 → 回写索引与分发”，流程高度确定且需要承载高并发、严格控制 Token 成本，必须采用程序员编排的确定性 DAG，而非让模型自主循环决策。

---

## 2. 系统架构与数据流图

```mermaid
flowchart TD
    A["客户端发帖 POST /api/v1/notes"] --> B["HTTP API 层 (Gin)"]
    B --> C["MySQL 同一事务写入: notes 表 + outbox_events 表"]
    C --> D["API 快速返回 200 OK (P99 < 30ms)"]

    C -.-> E["Outbox Relay Worker (批量扫描投递)"]
    E --> F["Redis Streams (xfeed:stream:note_events)"]

    F --> G["AI Workflow Worker (Consumer Group + 有界协程池)"]

    subgraph WF ["异步 AI 内容处理 Workflow (固定 DAG)"]
        G --> N1["节点 1: 规则敏感词过滤 + 内容 Hash 缓存校验"]
        N1 -- "命中缓存" --> N4
        N1 -- "未命中" --> N2["节点 2: 分级安全审核 (小模型初筛 -> 低置信度大模型复核)"]
        N2 -- "审核拒绝" --> REJ["标记 REJECTED + 发送通知 -> 短路终止"]
        N2 -- "审核通过" --> N3["节点 3: errgroup 并发调用 LLM"]
        N3 --> N3A["子节点 3a: 自动提取话题与分类标签 (Structured Output)"]
        N3 --> N3B["子节点 3b: 生成内容摘要与冷启动质量分"]
        N3A --> N4["节点 4: 结果校验 / 熔断降级兜底"]
        N3B --> N4
    end

    N4 --> DB["回写 MySQL (更新标签/摘要/质量分/状态)"]
    N4 --> MS["更新 Meilisearch 搜索索引"]
    N4 --> FEED["触发关注流推拉混合分发 + 推荐流 ZSET 冷启动入池"]
    G -- "重试耗尽" --> DLQ["Redis Streams 死信队列 (DLQ)"]
```

---

## 3. 数据库与 Redis 模型设计

### 3.1 MySQL 增量 DDL

```sql
-- 1. notes 表扩展 AI 处理字段
ALTER TABLE notes
    ADD COLUMN content_hash VARCHAR(64) NOT NULL DEFAULT '' COMMENT '标题+正文 SHA-256，用于缓存与幂等',
    ADD COLUMN ai_status VARCHAR(20) NOT NULL DEFAULT 'PENDING' COMMENT 'PENDING/PROCESSING/PASSED/REJECTED/DEGRADED',
    ADD COLUMN ai_tags JSON NULL COMMENT 'AI 提取的结构化话题标签列表',
    ADD COLUMN ai_summary VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'AI 生成的内容摘要',
    ADD COLUMN ai_quality_score DECIMAL(5,2) NOT NULL DEFAULT 50.00 COMMENT '冷启动内容质量分 0-100',
    ADD INDEX idx_content_hash (content_hash),
    ADD INDEX idx_ai_status (ai_status);

-- 2. AI Workflow 执行追踪表（观测耗时、Token 消耗、路由策略与降级原因）
CREATE TABLE ai_workflow_runs (
    id BIGINT PRIMARY KEY AUTO_INCREMENT,
    note_id BIGINT NOT NULL,
    trace_id VARCHAR(64) NOT NULL,
    status VARCHAR(20) NOT NULL COMMENT 'RUNNING/SUCCESS/REJECTED/DEGRADED/FAILED',
    cache_hit TINYINT(1) NOT NULL DEFAULT 0,
    audit_route VARCHAR(20) NOT NULL DEFAULT '' COMMENT 'RULE/SMALL_MODEL/LARGE_MODEL',
    prompt_tokens INT NOT NULL DEFAULT 0,
    completion_tokens INT NOT NULL DEFAULT 0,
    latency_ms INT NOT NULL DEFAULT 0,
    degrade_reason VARCHAR(128) NOT NULL DEFAULT '',
    error_message TEXT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    UNIQUE KEY uk_note_trace (note_id, trace_id),
    INDEX idx_note_id (note_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
```

### 3.2 Redis Key 规划

| Key 模板 | 数据结构 | TTL | 用途 |
| :--- | :--- | :--- | :--- |
| `xfeed:stream:note_events` | Stream | 持久化（`MAXLEN ~ 100000`） | 主业务事件流，Consumer Group 消费 |
| `xfeed:stream:note_events:dlq` | Stream | 持久化 | 超过最大重试次数的死信消息，供低峰补偿任务处理 |
| `xfeed:ai:idem:{note_id}:{hash}` | String | 24h | 消费幂等锁（`SETNX`），防止消息重投导致重复烧 Token |
| `xfeed:ai:cache:{content_hash}` | String (JSON) | 24h | 相同正文 AI 结果缓存（审核/标签/摘要），命中跳过 LLM |

---

## 4. 核心 Workflow 节点与工程治理

### 4.1 可靠投递与双重幂等防重

* **Consumer Group + PEL 接管**：Worker 使用 `XREADGROUP` 消费消息；后台定时协程每 30 秒调用 `XAUTOCLAIM`，认领因其他 Worker 崩溃超过 60 秒未 `XACK` 的 Pending 消息。
* **双重幂等保证（防重复扣费）**：
  1. **Redis 抢占锁**：消费前执行 `SET xfeed:ai:idem:{note_id}:{hash} 1 NX EX 300`，抢占失败说明已有协程正在处理或已完成；
  2. **MySQL 乐观状态机**：最终回写时带条件 `WHERE id = ? AND ai_status IN ('PENDING', 'PROCESSING')`。

### 4.2 DAG 节点执行细节

1. **节点 1（规则敏感词 + 内容哈希缓存）**
   * 本地词典/正则毫秒级拦截明确违规内容；
   * 计算 `sha256(title + body)` 查询 `xfeed:ai:cache:{content_hash}`，命中则直接复用历史审核与标签结果，0 Token 消耗。
2. **节点 2（分级模型安全审核 + 条件分支）**
   * 优先调用快且低价的小模型（或规则打分）输出 `{ "decision": "PASS|REJECT|UNCERTAIN", "confidence": 0.92, "reason": "..." }`；
   * 仅当 `decision == "UNCERTAIN"` 或 `confidence < 0.80` 时路由给强模型复核；
   * 审核拒绝时直接更新 `ai_status = REJECTED`、写通知并 `XACK`，短路终止后续耗时节点。
3. **节点 3（`errgroup` 并发内容理解）**
   * 审核通过后，使用 `errgroup.WithContext(ctx)` 并行执行两个子任务：
     * **子节点 3a**：自动话题打标与分类（开启 Structured Output JSON Schema 强约束）；
     * **子节点 3b**：生成 50 字摘要 + 0~100 冷启动内容质量分。
   * 将总耗时从串行 `3s + 3s = 6s` 压缩到并行 `max(3s, 3s) ≈ 3s`。
4. **节点 4（回写与下游触发）**
   * 更新 MySQL `notes` 表与 `ai_workflow_runs` 埋点表；
   * 写入 Meilisearch（包含 `ai_tags` 与 `ai_summary`，提升检索召回）；
   * 触发原有**关注流推拉混合分发**（普通作者 Pipeline 写扩散，大 V 读扩散）以及**推荐流 Redis ZSET 入池**（用 `ai_quality_score` 作为新笔记冷启动初始基础分）。

### 4.3 面向“不稳定 LLM RPC”的五道工程防线

| 风险类型 | 治理方案 | Go 实现要点 |
| :--- | :--- | :--- |
| **高并发打爆上游 RPM/TPM** | 限流 + 有界并发池 | 固定大小 Worker Goroutine 池（如 20 并发）+ `golang.org/x/time/rate` 令牌桶限流 |
| **偶发 429 / 5xx / 网络超时** | 指数退避重试 | 单次请求 `context.WithTimeout(8s)`；仅对 `429 / 5xx / DeadlineExceeded` 指数退避 + Jitter 重试最多 3 次，4xx 业务错不重试 |
| **模型服务整体不可用** | 熔断器 | 引入 `sony/gobreaker`：60 秒窗口请求 >= 20 且错误率 > 50% 打开熔断 30 秒，半开状态放行 3 个探针 |
| **输出格式飘移（非法 JSON）** | 强校验 + 自修复 | `response_format: json_schema` 约束 + Go `struct` 字段校验（标签 1~5 个、分数 0~100）；解析失败时把具体错误拼回 Prompt 自动修复 1 次 |
| **AI 全挂阻塞主业务** | 优雅降级 + DLQ 补偿 | 熔断触发或重试耗尽时标记 `ai_status = DEGRADED`，走规则提取默认标签 + 赋予默认分 `50.0`，**保证笔记照常进入搜索与 Feed 流**；消息转入 DLQ 待低峰补偿 |

---

## 5. 代码目录结构与核心 Go 接口

### 5.1 增量目录规划

```text
XFeedSystem/
├── cmd/
│   ├── api/                 # 原有 HTTP API 入口
│   ├── outbox-relay/        # Outbox 批量轮询投递进程
│   ├── ai-worker/           # 新增：AI Workflow 独立消费 Worker
│   └── mock-llm/            # 新增：本地故障注入 Mock LLM Server（压测专用）
├── internal/
│   ├── llm/
│   │   ├── client.go        # 统一 LLMClient 接口（支持真实模型与 Mock 无缝切换）
│   │   ├── openai.go        # OpenAI 兼容协议实现（兼容 DeepSeek/Qwen/OpenAI）
│   │   ├── resilience.go    # 装饰器模式：限流 + 熔断 + 指数退避重试 + 指标埋点
│   │   └── validator.go     # Structured Output 强校验与 1 次自修复封装
│   ├── workflow/
│   │   ├── engine.go        # DAG 执行引擎与 ai_workflow_runs 写入
│   │   ├── node_cache.go    # 节点 1：敏感词规则 + Redis Hash 缓存
│   │   ├── node_audit.go    # 节点 2：分级路由安全审核
│   │   ├── node_enrich.go   # 节点 3：errgroup 并发打标/摘要/质量打分
│   │   └── fallback.go      # 降级兜底规则实现
│   └── worker/
│       └── note_consumer.go # Redis Streams Consumer Group、幂等、XAUTOCLAIM、DLQ
```

### 5.2 核心接口设计（装饰器分层）

```go
package llm

import "context"

type ChatRequest struct {
	Model          string
	SystemPrompt   string
	UserPrompt     string
	JSONSchemaName string
	JSONSchema     map[string]any
	Temperature    float32
}

type Usage struct {
	PromptTokens     int
	CompletionTokens int
}

// Client 屏蔽上游模型差异，方便用装饰器叠加限流、熔断、重试与 Mock 压测
type Client interface {
	ChatJSON(ctx context.Context, req ChatRequest) (rawJSON string, usage Usage, err error)
}
```

---

## 6. 本地 Mock 压测与量化指标采集

> [!IMPORTANT]
> **用低成本拿真实压测数据**：无需花大量费用压测商业 API。实现一个约 100 行的 `cmd/mock-llm` HTTP 服务（兼容 `/v1/chat/completions`），通过环境变量可控注入真实线上故障：
> * `MOCK_LATENCY_MS=800,2500`：随机慢响应延迟
> * `MOCK_ERROR_RATE=0.10`：10% 概率返回 `429 Too Many Requests` / `502`
> * `MOCK_BAD_JSON_RATE=0.05`：5% 概率输出非法 JSON 或越界字段
> * `MOCK_DOWN=true`：模拟上游彻底宕机，验证熔断打开与降级兜底链路

使用 `vegeta` / `wrk` 压测发帖接口，并配合真实大模型跑 100 条社区笔记小样本，采集以下 **4 组可写入简历的真实数据**：
1. **异步解耦延迟收益**：同步调 AI vs `Outbox + Redis Streams` 异步化，发帖接口 P99 延迟对比（例如 `~4.2s` → `< 35ms`）。
2. **并发编排耗时收益**：节点 3 串行 vs `errgroup` 并发，单条笔记 Workflow 平均耗时降幅（约 `35%~45%`）。
3. **成本优化收益**：规则过滤 + 内容 Hash 缓存 + 小模型前置分级路由，在测试样本下减少的大模型调用次数与 Token 节省比例。
4. **故障容错与降级验证**：故障注入（10% 异常 + 5% 脏 JSON + 模拟宕机）下，自修复成功率、重试/降级最终处理率及主发帖链路 0 阻塞表现。

---

## 7. 开发验收清单与面试自检

### 7.1 开发验收清单（建议第 1 周完成）
- [ ] 完成 `notes` 增量字段与 `ai_workflow_runs` 建表迁移。
- [ ] 实现 `cmd/mock-llm`（支持延迟、429/5xx、脏 JSON 与宕机注入）。
- [ ] 实现 `internal/llm`（OpenAI 兼容客户端 + 限流/熔断/指数退避重试装饰器 + Structured Output 校验自修复）。
- [ ] 实现 `internal/workflow` 4 节点 DAG 与降级兜底，接入 `XFeedSystem` 原有搜索与 Feed 分发链路。
- [ ] 实现 `note_consumer`（Consumer Group + `XAUTOCLAIM` + Redis/DB 双幂等 + DLQ）。
- [ ] 跑完本地压测与故障注入，记录 4 组核心指标。

### 7.2 面试高频深挖自检
1. **为什么用 Redis Streams 而不是 Kafka？如果 Redis 挂了丢消息怎么办？**
   * 结合中小规模体量与运维成本选型；更重要的是前置有 **MySQL Outbox 表**，哪怕 Redis Streams 全丢，也能从 Outbox 未完成状态重新扫表补偿投递，保障最终一致性。
2. **Outbox 表越积越大，轮询扫描把 MySQL 打满怎么办？**
   * 建 `(status, next_retry_at)` 联合索引只扫少量待投递记录并批量拉取；已投递数据定期归档清理；高并发演进方向是用 Canal/Debezium 监听 Binlog 替代定时扫表。
3. **AI 审核要 3 秒，用户刚发完笔记立刻刷新主页看不到怎么办？**
   * 采用经典**写后读一致性**策略：作者本人视角优先读个人最新草稿/审核中状态（前端显示“发布成功，审核中”），审核通过后再正式扇出至粉丝时间线和公共推荐池。
4. **消息重投导致重复调大模型怎么防？降级后的笔记丢失了 AI 标签怎么补？**
   * Redis `SETNX` 锁 + `content_hash` 缓存 + DB 乐观状态机三重幂等防重；降级笔记标记 `DEGRADED` 并入 DLQ，模型恢复后由低峰定时补偿任务补跑 AI 流水线并刷新 Meilisearch 与推荐分。
