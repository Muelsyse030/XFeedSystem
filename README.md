# XFeedSystem

XFeedSystem 是一个基于 Go 和 Gin 的内容社区后端。它提供**推荐流 V2**、**关注时间线**、**异步 AI 内容处理 Workflow** 和 Meilisearch 全文搜索，支持图文与视频笔记、阅读历史、话题、评论、收藏、通知和站内信。API 处理请求，独立 Worker 通过事务性 Outbox 和 Redis Streams 处理 AI 审核与增强、Feed 更新、搜索索引、通知与计数。前端为 React SPA（`xfeed-discover-page-source`）。

## 技术栈

| 层 | 技术 |
|---|---|
| API | Go 1.24 · Gin · GORM（PrepareStmt 预编译） |
| 存储 | MySQL 8（Docker）· Redis 7（Docker） |
| 事件 | 事务性 Outbox（MySQL）· Redis Streams（feed/search/ai/notify/counter 五消费组 + AI DLQ） |
| AI | OpenAI 兼容协议（DeepSeek / 通义千问 / OpenAI）· 4 节点固定 DAG · 限流/重试/熔断/自修复 |
| 搜索 | Meilisearch（Docker） |
| 部署 | nginx（TLS/反代/keepalive）· systemd · Docker Compose |
| 文件 | 腾讯云 COS |

## 架构

```mermaid
graph LR
    U[浏览器/客户端] --> N[nginx :80/:443]
    N -->|keepalive 64| A[Go API :8000]
    A --> M[(MySQL)]
    A --> R[(Redis)]
    A --> S[Meilisearch]
    A --> O[COS]
    N --> D[前端 dist]
    W[xfeed-worker] -->|批量轮询 outbox_events + AI 回写| M
    W -->|Redis Streams 五消费组 + 计数/AI缓存/DLQ| R
    W --> S
    W -->|OpenAI 兼容 HTTP| L[LLM API / mock-llm]
```

## 核心设计：事件驱动（Outbox + Redis Streams）

写请求在 API 进程完成业务写入，所有“副作用”（AI 审核增强、Feed 打分、Following Fanout、搜索索引、通知、互动计数）由独立 worker 进程异步消费事件完成：

- **事务性 Outbox**：业务写入与事件在同一个 MySQL 事务里提交（`outbox_events` 表）；点赞/收藏/评论/关注/笔记增删改以及 AI 审核通过/降级后的 `note.published` 都会同事务写一条事件，不丢事件。入队只 INSERT 一次，EventID 由 Relay 领取时注入。
- **Relay**：worker 周期领取待发布事件（`SKIP LOCKED` 防止多实例互抢），按批 Pipeline `XADD` 到 Redis Streams 后**批量标记已发布**；发布失败整批累加重试次数（`attempts`）。批量与间隔走 `config.yaml` 的 `event.relay` 配置（默认 500 条/100ms）。
- **消费组**：`xfeed:feed` / `xfeed:search` / `xfeed:ai` / `xfeed:notify` / `xfeed:counter` 五个消费组各自独立推进游标、互不拖累；批量 `XReadGroup`（默认 64 条）+ 批量 `XAck`，失败消息不 ack、留在 pending 由 `XAutoClaim` 恢复。
- **职责划分**：
  - ai 组：消费 `note.created`，执行异步 AI Workflow，乐观条件更新 `notes`（`PENDING → PASSED / REJECTED / DEGRADED`）并记录 `ai_workflow_runs`；仅 `PASSED` 与 `DEGRADED` 写入 `note.published` Outbox 事件，`REJECTED` 不公开；
  - feed 组：消费 `note.published` / 变更 / 互动事件，维护全局打分 ZSET 并驱动 Following Fanout。回退旧推荐流时继续清理旧版页缓存；
  - search 组：回读 MySQL（真相源）同步 Meilisearch（包含 `ai_summary`、`ai_tags`、`ai_quality_score`）；
  - notify 组：整批去重创建站内通知与 @提及，未读数走 Redis Pipeline；
  - counter 组：把点赞/收藏/一级评论事件**聚合后 INCRBY** 进 Redis 计数键，再由独立 Flusher 每 2s 批量 `CASE WHEN` 落库（失败回滚 Redis，不丢计数）。
- **幂等**：AI 幂等 = Redis `xfeed:ai:idem:{note_id}:{event_id}`（`SET NX`，5m）+ MySQL `ai_status = 'PENDING'` 条件更新 + `ai_workflow_runs (note_id, trace_id)` 唯一约束；通知幂等 = `notifications` 表 `(event_id, user_id)` 数据库唯一约束 + `ON CONFLICT DO NOTHING` 批量插入；计数幂等 = `cntdedup:{event_id}`（`SET NX`，24h），消费前先去重再聚合。
- **配置化与监控**：relay/consumer/counter 参数集中在 `config.yaml` 的 `event` 段，AI 参数在 `ai` 段；worker 每 10s 打点 outbox 积压与各消费组 `XPENDING`（含 `pending_ai`）。
- **多实例安全**：计数器落库与打分周期重算收归 worker，API 多实例不会重复执行。

## 核心设计：异步 AI 内容处理 Workflow

发帖接口 `POST /notes` 只将新笔记标为 `PENDING` 并写入 Outbox，毫秒级返回（主链路零阻塞）；独立 Worker 中的 `xfeed:ai` 消费组执行固定 4 节点 DAG（`internal/workflow`）：

1. **节点 1（文本规整 + 敏感词 + 内容 Hash 缓存）**：纯文本/富文本去 HTML 与空白规整 → 计算 SHA-256 `content_hash` → 本地敏感词规则短路拦截（`RULE`，0 Token）→ 查询 Redis 缓存 `xfeed:ai:cache:{content_hash}`，命中直接 0 Token 复用结果（仅缓存确定性终态 `PASSED` / `REJECTED`，绝不缓存 `DEGRADED`）。
2. **节点 2（分级安全审核）**：先由 `SmallModel` 初筛，仅当返回 `UNCERTAIN` 或置信度低于 `0.80` 时升级至 `LargeModel` 复核；审核拒绝（`REJECT`）时短路终止，跳过耗时的节点 3。
3. **节点 3（并发内容理解）**：使用标准库并发控制同时执行“话题打标（1~5 个标签）”和“摘要 + 冷启动质量分（0~100）”，任一子任务失败立即取消另一侧并保留根因错误，耗时从串行压缩至并行 `max(t1, t2)`。
4. **节点 4（落库、降级与下游联动）**：
   - **可见性隔离**：`PublicNoteAIStatuses()` 仅放行 `LEGACY` / `PASSED` / `DEGRADED`，Feed、搜索、主页、收藏、阅读历史与游客详情自动过滤 `PENDING` 与 `REJECTED`（作者本人可见）；
   - **搜索与冷启动联动**：`ai_tags` 与 `ai_summary` 写入 Meilisearch 参与全文检索；`ai_quality_score` 乘入推荐流 V2 新笔记 48 小时冷启动加权（范围 `[0.5x, 1.5x]`，50 分对应 `1.0x`）；
   - **不稳定 LLM 治理（`internal/llm` 装饰器）**：纯标准库实现令牌桶限流、单次超时、指数退避 + Equal Jitter 重试（仅重试 429/5xx/超时，4xx 业务错与 `context.Canceled` 不重试）、三态熔断器（`Closed / Open / Half-Open`，含 `generation` 防旧请求串台）以及 `ChatTyped` 结构化输出强校验 + 最多 1 次自修复；
   - **优雅降级与追踪**：上游宕机、熔断打开或自修复失败时降级为 `DEGRADED`（规则提取默认标签/摘要 + 默认分 `50.0`），笔记照常发布不阻塞主业务，同时写入 `ai_workflow_runs`（记录路由、缓存命中、Token 消耗、耗时、降级原因）并将消息写入死信流 `xfeed:events:dlq`。

完整设计见[异步 AI Workflow 开发文档](docs/xfeed_ai_workflow_dev_doc.md)。

## 核心设计：推荐流 V2（`foryou`）

推荐流从共享的 Redis ZSET `feed:engine:v1:0` 取基础分最高的 1,000 条已发布笔记作为候选。基础分由互动量、时间衰减、48 小时新笔记保底分（叠加 `ai_quality_score` 冷启动倍率 `[0.5x, 1.5x]`，默认 50 分对应 `1.0x`）和阅读转化率计算。Worker 根据事件更新单条分数，每 5 分钟对账并重算仍处于保底期的笔记。API 实例通过 Redis 协调全局榜单重建。

- **登录用户**按关注作者、关注话题和类型偏好排序，用曝光疲劳度降低重复展示的内容权重。最近 2 小时曝光过的笔记排在新鲜候选之后。多样性重排分散同作者、同话题与同类型内容，候选充足时从未曝光内容中选出探索位。
- **登录分页**按用户的 Redis 会话快照读取。快照保留 30 分钟，翻页时续期，3 秒内的重复首页请求可复用快照。每次返回时重新检查笔记可见性与双向拉黑关系。单轮结束后可生成新一轮，最多 3 轮。
- **游客**使用随机种子重新排列全局候选，同一轮沿游标继续读取。匿名页面缓存 1 分钟，仅累计全局曝光量。
- **不感兴趣**会从新建快照中移除对应笔记，并按类型降低个性化权重。用户可以撤销隐藏。

普通翻页原样传回 `next_cursor`，为空时结束。登录用户主动刷新可传 `cursor=u1.new.1.0` 来新建快照。笔记被过滤后可能出现 `items` 为空且仍有 `next_cursor` 的页面。

V2 默认启用。设置 `XFEED_FORYOU_V2=0` 可回退旧推荐流，API 和 Worker 使用同一值。参数与游标协议见[推荐流 V2 开发文档](docs/foryou-feed-v2-development.md)。

## 核心设计：关注时间线（Following Feed）

`following` feed 采用 **Redis Timeline 混合 Fanout**：普通作者发布时写扩散，大 V（默认粉丝数 ≥ 10,000，可用 `XFEED_FOLLOWING_THRESHOLD` 调整）发布时只写作者时间线、读端拉取合并。HTTP 请求不等待 fanout，全部由 feed 消费组事件驱动：

- **写路径**（`internal/service/following_fanout_service.go`）：
  - 发布笔记：先写作者时间线 `feed:author:{aid}`（必写，Celebrity Pull 数据源）；粉丝 < 10,000 再按 500 人/批 Pipeline 写进每个粉丝的 `feed:following:{uid}`；
  - 关注：回填该作者最近 100 条，关注后立刻能看到近期内容；取关：尽力清理该作者内容；
  - 删除笔记：只同步删作者时间线，粉丝侧 Timeline 保留 stale ID，读时按 published 状态与关注关系校验 + 惰性清理。
- **读路径**（`internal/service/following_feed_service.go`）：用户 Timeline + 各大 V 作者 Timeline 做 **K 路归并**（大顶堆按 (published_at, noteID) 倒序）→ 去重 → follow/block 读时过滤 → 批量水合 → 键集游标分页；Redis 未命中/异常时降级 MySQL 兜底，并异步物化冷启动 Timeline（带防惊群锁）。
- Timeline 只存 `noteID + published_at 毫秒`，正文始终以 MySQL 为准；每个 Timeline 保留最近 800 条（ZADD + Trim 同一条 Pipeline）。
- 与 foryou 的关系：foryou 是“先生成候选再排序”，following 是“先物化时间线再合并读取”，两条管线相互独立。

## 核心功能

| 功能 | 说明 |
|---|---|
| 笔记 | 富文本（白名单清洗）/ 视频 / 多图；正文首图自动作为封面；编辑自动留档，作者可查看/恢复最近 50 个版本 |
| AI 审核与增强 | 异步安全审核（`REJECTED` 仅作者可见）、自动提取话题标签/摘要/冷启动质量分、内容 Hash 缓存、限流熔断降级与执行追踪 |
| 推荐流 V2 | 登录用户使用个性化会话快照，游客使用随机种子分页，新帖叠加 AI 质量分冷启动加权 |
| 关注 Feed | 关注的人时间线，Redis Timeline 混合 Fanout（写扩散 + 大 V 拉取），游标分页 |
| 阅读历史 | 登录后打开已发布笔记时记录最近阅读时间，重复打开更新同一条记录 |
| 互动 | 点赞、收藏、评论、关注、拉黑（计数异步聚合落库） |
| 话题 | 正文 `#话题` 自动提取，热度榜/搜索；可关注话题，关注话题的内容在 Feed 中加权 ×1.5 |
| 搜索 | Meilisearch 全文搜索（标题/内容/AI 摘要/AI 标签）+ 用户按用户名前缀搜索 |
| 通知 | 点赞/评论/回复/关注/@提及站内通知（批量去重创建），未读数、已读管理 |
| Feed 不感兴趣 | 隐藏单条笔记，按类型降低个性化权重，支持撤销 |
| 站内信 | 发信（幂等键防重）、会话列表、与单用户聊天、未读数、已读、双向软删 |
| 举报 | 笔记/评论/用户/私信举报（内容快照 + 每日限额），管理员队列处置 |
| 管理后台 | 用户列表/封禁/删除、笔记与评论删除、举报处理、系统统计 |

## 目录结构

```
cmd/api/           # API 入口
cmd/worker/        # worker 进程（outbox relay + 五消费组 + counter 落库/flusher）
cmd/mock-llm/      # 本地故障注入 Mock LLM 服务（兼容 /v1/chat/completions）
configs/           # config.yaml + 数据库初始化
internal/
  cache/           # Redis 封装（Feed ZSET、推荐流会话与曝光、关注时间线、计数、AI 缓存/幂等锁）
  events/          # 事件契约（类型、DLQ 与 Payload）
  handler/         # Gin handlers（含原始字节缓存逻辑）
  llm/             # OpenAI 兼容客户端 + 限流/重试/熔断装饰器 + Structured Output 校验自修复
  middleware/      # JWT、管理员鉴权、慢请求/错误日志
  model/           # GORM 模型（含 AIWorkflowRun）
  outbox/          # 事务性 Outbox（事件写入 + relay）
  pkg/cursor/      # 游标编解码（推荐流会话 / 时间游标 / HTML 清洗与摘要截断）
  queue/           # Redis Streams 消费组（单条/批量消费）
  repo/            # 数据访问层
  routers/         # 路由注册 + pprof 开关
  service/         # 业务逻辑（Feed 引擎、关注 Fanout/时间线、通知批量、站内信、举报等）
  workflow/        # 异步 AI 4 节点固定 DAG（敏感词/缓存、分级审核、并发增强、降级兜底）
deploy/            # 生产 Docker Compose、API/Worker systemd 单元、安装脚本
migrations/        # SQL 迁移
scripts/           # 本地 Docker Compose 和测试数据脚本
```

## 快速开始

需要 Go 1.24+、Docker 和 Docker Compose。

### 启动依赖并迁移数据库

```bash
docker compose -f scripts/docker-compose.yaml up -d
```

本地 Compose 启动 MySQL（3308）、Redis（6380）和 Meilisearch（7700）。MySQL 就绪后，在空库上按编号执行迁移。

```bash
make docker-migrate
```

已有数据库按编号补跑未执行的迁移。升级至阅读历史与异步 AI Workflow 版本时，依次执行 [`017_read_history.sql`](migrations/017_read_history.sql) 和 [`018_ai_workflow.sql`](migrations/018_ai_workflow.sql)（为 `notes` 扩展 AI 字段、把旧笔记标为 `LEGACY`，并创建 `ai_workflow_runs` 表）。

### 运行 API、Worker 与 AI 服务

**方式 1：本地零成本联调 / 故障注入（默认连接 `cmd/mock-llm`）**

在三个终端分别运行：

```bash
go run ./cmd/mock-llm
XFEED_COS_ENABLE=false make run
go run ./cmd/worker
```

`cmd/mock-llm` 默认监听 `:18081`，支持环境变量注入延迟、随机 `429/502`、脏 JSON 与宕机：`MOCK_LATENCY_MS=800,2500`、`MOCK_ERROR_RATE=0.10`、`MOCK_BAD_JSON_RATE=0.05`、`MOCK_DOWN=true`。

**方式 2：连接真实大模型（如 DeepSeek / 通义千问 / OpenAI）**

无需修改代码，启动 Worker 前通过 `XFEED_AI_*` 环境变量（或在项目根目录 `.env` 中写入 `XFEED_AI_API_KEY`）覆盖即可：

```bash
XFEED_AI_BASE_URL=https://api.deepseek.com \
XFEED_AI_API_KEY=your_api_key \
XFEED_AI_SMALL_MODEL=deepseek-chat \
XFEED_AI_LARGE_MODEL=deepseek-chat \
XFEED_AI_USE_JSON_SCHEMA=false \
go run ./cmd/worker
```

默认连接地址在 [`configs/config.yaml`](configs/config.yaml) 中。若修改了本地依赖的地址或密码，在两个进程的环境中设置相应的 `XFEED_*` 变量。事件批量大小和刷库间隔由 `event` 段配置，AI 限流/超时/重试由 `ai` 段配置，访问日志可用 `XFEED_REQUEST_LOG=0` 关闭。

启动后访问 `http://localhost:8000/health/ready` 检查 API 依赖是否就绪。

## 部署

### Docker Compose

复制 [`.env.example`](.env.example) 为 `.env`（建议 `chmod 600 .env`）并填写生产配置。MySQL DSN、Redis 和 Meilisearch 分别使用 `mysql:3306`、`redis:6379`、`http://meilisearch:7700`。设置 `MYSQL_ROOT_PASSWORD`、`MEILI_MASTER_KEY`、匹配的 `XFEED_MEILISEARCH_API_KEY` 和 `XFEED_JWT_SECRET`。启用上传时配置腾讯云 COS，关闭上传时设置 `XFEED_COS_ENABLE=false`。

AI 配置通过 `.env` 中的 `XFEED_AI_*` 变量**仅透传给 `worker` 容器**（`api` 容器不持有大模型密钥）：
- DeepSeek：`XFEED_AI_BASE_URL=https://api.deepseek.com`，`XFEED_AI_SMALL_MODEL=deepseek-chat`，`XFEED_AI_USE_JSON_SCHEMA=false`
- 通义千问：`XFEED_AI_BASE_URL=https://dashscope.aliyuncs.com/compatible-mode/v1`，`XFEED_AI_SMALL_MODEL=qwen-turbo`，`XFEED_AI_LARGE_MODEL=qwen-max`，`XFEED_AI_USE_JSON_SCHEMA=false`
- OpenAI：`XFEED_AI_BASE_URL=https://api.openai.com`，`XFEED_AI_SMALL_MODEL=gpt-4o-mini`，`XFEED_AI_LARGE_MODEL=gpt-4o`，`XFEED_AI_USE_JSON_SCHEMA=true`

```bash
compose() { docker compose --env-file .env -f deploy/docker-compose.prod.yaml "$@"; }
compose up -d --wait mysql
```

在空库上执行以下迁移命令。升级已有库时，将循环中的 `migrations/*.sql` 替换为尚未执行的迁移文件，按编号执行。

```bash
(
  set -e
  for file in migrations/*.sql; do
    compose exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot feed_system' < "$file"
  done
)
```

迁移成功后启动 API、Worker 和其余依赖。API 和 Worker 由同一个 Dockerfile 构建，镜像内置 `ca-certificates`，默认共同启用推荐流 V2。

```bash
compose up -d --build
compose ps
compose logs -f worker
```

### 二进制与 systemd

`make deploy SERVER=user@host` 会同时编译打包 `xfeed-api` 与 `xfeed-worker`、配置、迁移及双 systemd 单元（[`deploy/xfeed-api.service`](deploy/xfeed-api.service) 与 [`deploy/xfeed-worker.service`](deploy/xfeed-worker.service)），上传后通过 `deploy/install.sh update` 自动平滑更新并重启两个服务。部署前在目标库应用待执行的 SQL 迁移，并按 [`.env.example`](.env.example) 在 `/opt/xfeed/.env` 中配置数据库、Redis、Meilisearch 与 `XFEED_AI_*` 环境变量。现有 nginx 部署可继续通过 `/api/` 反代 API 的 8000 端口，并提供 TLS 终止和连接复用。

## API 概览

公开接口：

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/register` `/login` | 注册 / 登录（返回 JWT） |
| GET | `/feed?type=foryou&cursor=&limit=` | 推荐流 V2（登录个性化 / 游客随机，游标分页） |
| GET | `/notes/:id` | 笔记详情（匿名走字节缓存） |
| GET | `/topics/hot` `/topics/:id/feed` `/topics/suggest` | 话题 |
| GET | `/users/:id` `/users/:id/notes` | 用户主页 / 用户笔记 |
| GET | `/users/:id/following` `/users/:id/followers` | 关注 / 粉丝列表 |
| GET | `/search?q=` | 全文搜索（Meilisearch） |
| GET | `/health/live` `/health/ready` | 健康检查 |

登录接口（JWT）：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/me` `/me/favorites` `/me/notifications*` | 个人中心 / 收藏 / 通知 |
| GET | `/feed?type=following&cursor=&limit=` | 关注时间线，游标分页 |
| GET | `/me/history?cursor=&limit=` | 本人的阅读历史，按最近阅读倒序，默认 20 条、最多 50 条 |
| GET | `/users/search?username=` | 按用户名前缀搜索用户 |
| POST/DELETE | `/feed/hide` `/feed/hide/:noteId` | 不感兴趣（隐藏笔记）/ 撤销 |
| POST/DELETE | `/topics/:id/follow` | 关注 / 取关话题 |
| GET | `/me/topics` | 我关注的话题列表 |
| POST/PATCH/DELETE | `/notes` `/notes/:id` `/notes/:id/like` `/favorite` `/comments` | 发布 / 删除 / 点赞 / 收藏 / 评论 |
| GET | `/notes/:id/versions` `/notes/:id/versions/:vid` | 笔记版本列表 / 版本详情（仅作者） |
| POST | `/notes/:id/restore/:vid` | 恢复指定版本（仅作者） |
| POST/DELETE | `/users/:id/follow` `/users/:id/block` | 关注 / 拉黑 |
| POST | `/upload/image` `/upload/video` | 图片 / 视频上传（COS） |
| POST | `/messages` | 发送站内信（`client_message_id` 幂等） |
| GET | `/conversations` | 会话列表（游标分页） |
| GET | `/messages?peer_id=` | 与指定用户的聊天记录 |
| PATCH | `/messages/read` | 标记与某人会话已读 |
| GET | `/messages/unread-count` | 未读消息总数 |
| DELETE | `/messages/:id` | 删除单条消息（软删） |
| POST | `/reports` | 举报笔记/评论/用户/私信 |

管理接口（管理员）：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/admin/users` | 用户列表 |
| PATCH | `/admin/users/:id/ban` | 封禁 / 解封 |
| DELETE | `/admin/notes/:id` `/admin/comments/:id` | 删除笔记 / 评论 |
| GET | `/admin/stats` | 系统统计 |
| GET | `/admin/reports?status=` | 举报队列（0=待处理） |
| PATCH | `/admin/reports/:id` | 处置举报（成立→删除/封禁，驳回→标记） |

阅读历史返回 `data.items` 和 `data.next_cursor`，每条记录包含 `viewed_at` 和笔记摘要。其余接口参数与响应示例见 [API 文档](docs/api.md)与 [OpenAPI 定义](docs/openapi.yaml)。

## 历史性能基线

以下数据来自 2026 年 9 月的 v7.1 基线（8 vCPU / 15 GB，nginx → 2 个 API 实例和 1 个 Worker），测试早于推荐流 V2。

| 指标 | 数值 |
|---|---|
| 混合场景（80/20，13 接口，20-1000 并发） | ~4.5-4.8K QPS 平台，全程 0% 错误（100c p99 183ms / 500c p99 766ms） |
| 热点点赞 / 热点评论（单笔记） | ~2.3-2.9K QPS，0% 错误 |
| 事件管道（评论洪峰 ~2,750/s） | Relay 批量发布 >5,000/s，outbox 积压洪峰期内排空，四消费组 pending ~0 |
| 一致性 | `comment_count == 评论行数`，计数零丢失（最终一致，正常零延迟） |

关键优化：事件管道批量化（relay XADD / consumer XAck / notify INSERT / counter INCRBY 全走 Pipeline）、事件参数配置化、XPENDING 积压监控、GORM PrepareStmt、MySQL/Redis 连接池、Feed 字节缓存与每用户排名缓存、nginx keepalive/gzip。

## 运维

### 日志

生产环境只记录慢请求（>500ms）和错误（status>=400），见 `internal/middleware/logger.go`；压测时可用 `XFEED_REQUEST_LOG=0` 关闭访问日志。

```bash
journalctl -u xfeed-api -u xfeed-worker -f
```

### pprof

压测/排障时可临时开启（用完必须关闭）：

```bash
echo 'ENABLE_PPROF=1' | sudo tee -a /opt/xfeed/.env
sudo systemctl restart xfeed-api
curl -s -o /tmp/cpu.pprof 'http://127.0.0.1:8000/debug/pprof/profile?seconds=30'
go tool pprof -http=:8081 /tmp/cpu.pprof
```

### 缓存与引擎

- 全局基础分使用 `feed:engine:v1:0`，由 Worker 增量更新。API 多实例通过 Redis 协调重建。
- 推荐流 V2 使用 `feed:sess:{uid}:{sid}` 缓存会话快照，`feed:sess:last:{uid}` 支持首页短时复用，`feed:seen:{uid}` 保留最近曝光记录（最多 2,000 条，TTL 7 天）。游客页面使用 `feed:anon:page:*`。
- 事件流：Redis Streams `xfeed:events`，消费组 `xfeed:feed` / `xfeed:search` / `xfeed:ai` / `xfeed:notify` / `xfeed:counter`；AI 缓存键 `xfeed:ai:cache:{content_hash}`（TTL 24h），消费幂等锁 `xfeed:ai:idem:{note_id}:{event_id}`（TTL 5m），降级死信流 `xfeed:events:dlq`；通知幂等依赖 `notifications (event_id, user_id)` 唯一约束；计数键 `counter:like|favorite|comment:{noteID}`，去重键 `cntdedup:{eventID}`。
- 关注 Timeline：`feed:following:{uid}` / `feed:author:{aid}`（毫秒时间戳 ZSET，各保留最近 800 条）。
- 字节缓存包括 `feed:following:raw:*`、`note:detail:raw:*` 和 `user:profile:raw:*`。`feed:foryou:raw:*`、`feed:page:raw:*` 和 `feed:user:*:rank` 服务于旧版推荐流。

## 已知限制

- 互动计数改为异步聚合落库（Redis → 每 2s 批量刷库）：正常延迟一个刷库周期，评论洪峰时随事件管道积压而拉长，但不丢计数。
- `following` 关注时间线：Redis 冷启动首请求走 MySQL SQL 分页兜底，并异步物化 Timeline；Redis 恢复后自动切回。
- 登录用户详情接口（含 is_liked/is_favorited）不走字节缓存。
- 登录推荐流快照过期后会重新排序，后续页面可能出现已看过的内容。
- 事件发布失败靠轮询重试（`attempts` 计数）；AI 降级笔记已写入 `xfeed:events:dlq`，但低峰自动补偿重跑任务与告警尚未实现。
- `xfeed:ai` 消费组当前按消费批次顺序处理单条消息，后续可通过有界并发协程池提升大模型调用吞吐。
