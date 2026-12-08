# 首页推荐流 V2 开发文档：会话快照 + 曝光疲劳度

| 项目 | 约定 |
| --- | --- |
| 版本 | For You V2 |
| 后端 | `XFeedSystem`，Go / Gin / MySQL / Redis |
| 前端 | `web/`，React / TanStack Query |
| 影响接口 | `GET /feed?type=foryou`（路径、参数、响应结构不变，仅游标语义变化） |
| 不涉及 | 关注流 `type=following`、话题页、搜索、基础分公式 |

## 1. 背景与目标

### 1.1 现状问题

当前首页排序是**确定性**的：同一用户在输入不变时排出完全相同的列表，刷新只会拿到同一个第一页。 [排序实现](../internal/service/feed_service.go) · [多样性](../internal/service/feed_diversity.go)

| 问题 | 原因 |
| --- | --- |
| 每次进首页内容几乎一样 | 无随机性；无用户维度曝光记录；首页整页缓存 + 排名缓存各 10s |
| 无限滚动会重复 / 漏内容 | 游标是位置偏移，排名缓存 10s 过期后重排，偏移对不上 |
| 同类型 / 热门话题整体沉底 | `diverseRank` 用全池出现次数做指数惩罚（`0.85^900 ≈ 0`），少数类型永远排在前面 |
| 多产作者的第 3 条以后永远不出现 | `MaxPerAuthor=2` 在全池输出阶段直接丢弃 |
| 24–48h 笔记的新内容保底分不更新 | `RescoreRecentNotes` 只重算 24h 内笔记，但 `NewNoteBoost` 持续 48h |

### 1.2 目标

1. **无限滚动**：登录用户同一快照内翻页顺序稳定、不重复，整池刷完后可续接新一轮。匿名用户在候选池不变时，每一轮不重不漏。
2. **每次进入首页尽量不同**：最近曝光过的内容后置，同分内容每次顺序不同。
3. **看过的不会永久消失**：曝光只降权、不删除；降权随时间恢复，没有新的高热内容时旧内容会重新出现。
4. **未登录用户**：纯随机。

### 1.3 已确认的产品约定

- **曝光定义**：笔记出现在首页接口的响应中即算曝光（服务端记录，不做前端可见性上报）。
- **未登录**：不做个性化，候选池纯随机顺序。
- **参数**：由开发方给出默认值（见第 3 节），集中定义，便于后续调参。

## 2. 方案总览

```mermaid
flowchart TD
    A["GET /feed?type=foryou"] --> B{"登录?"}
    B -- 否 --> C["匿名随机: hash(seed, id) 排序 + 键集游标"]
    B -- 是 --> D{"cursor 指向有效会话?"}
    D -- 是 --> E["从会话快照按 offset 切片"]
    D -- "否 / 空 / 过期" --> F["构建新会话快照"]
    F --> F1["候选: 全局打分 ZSET Top N"]
    F1 --> F2["过滤: 隐藏 / 拉黑"]
    F2 --> F3{"距上次曝光 < 冷却期?"}
    F3 -- 是 --> G["冷却层: 按上次曝光时间升序"]
    F3 -- 否 --> H["新鲜层: base x 个性化 x 疲劳度 x 随机扰动"]
    H --> H1["窗口贪心多样性重排 + 探索位"]
    H1 --> I["快照 = 新鲜层 ++ 冷却层, 写 Redis"]
    G --> I
    I --> E
    E --> J["水合 + 拉黑兜底过滤"]
    J --> K["记录曝光: 全局曝光数 + 用户 seen ZSET"]
    C --> J2["水合"] --> K2["只记全局曝光数"]
```

核心规则：

- **会话**：每次进入首页（空游标）生成一个会话，一次性排好整池顺序存为快照；滚动加载只读快照。
- **曝光疲劳度**：每个用户记录每条笔记的最后曝光时间和曝光次数，排序时乘一个随时间恢复的系数。
- **两层快照**：冷却期内（2h）曝光过的笔记放到快照尾部（按最早看过的优先），保证连续几次进首页内容不同；冷却期外的按疲劳度软降权。
- **随机扰动**：每个会话一个随机种子，分数乘一个约 ±20% 的随机因子，热度接近的内容每次顺序不同。

### 2.1 行为示例

站点有 200 条笔记，前端每页 12 条，用户每次进首页刷 3 页（36 条）：

| 时间 | 行为 | 结果 |
| --- | --- | --- |
| 10:00 | 进首页 | 新鲜层 Top 36 曝光，记入 seen |
| 10:20 | 再进首页 | 上次 36 条进冷却层（尾部），本次看到第 37–72 名左右，叠加随机扰动 |
| 10:40 | 再进首页并一直滚动 | 新鲜层剩余约 128 条刷完后进入冷却层，从 10:00 那批开始重新出现 |
| 13:00 | 进首页 | 10:00 那批已出冷却期，系数约 ×0.33，与未看过的内容混排；新发布的高热笔记排在最前 |
| 次日 10:00 | 进首页 | 前一天看过的内容系数约 ×0.88，基本恢复，可正常出现 |

## 3. 参数

集中定义在新文件 `internal/service/feed_params.go`，全部为常量（本期不做配置热更新）。

| 参数 | 默认值 | 含义 |
| --- | --- | --- |
| `SessionTTL` | 30 min | 会话快照过期时间，每次翻页滑动续期 |
| `SessionReuseWindow` | 3 s | 同一用户 3s 内重复请求首页复用上一个会话（防双击、StrictMode 双请求、压测打爆） |
| `SessionMaxRounds` | 3 | 一次浏览最多自动续接的轮数，防止小池子无限循环 |
| `SeenMaxSize` | 2000 | 用户 seen ZSET 最多保留条数（`2 × FeedCandidateLimit`） |
| `SeenTTL` | 7 d | seen ZSET 过期时间，每次写入续期 |
| `SeenCountResetAfter` | 7 d | 距上次曝光超过该时长，曝光次数重置为 1 |
| `CooldownWindow` | 2 h | 冷却期：期内曝光过的笔记进入快照尾部 |
| `FatigueP` | 0.9 | 最大惩罚幅度（冷却期刚结束时约 ×0.24） |
| `FatigueTau` | 12 h | 恢复时间常数（单次曝光） |
| `FatigueCountCap` | 4 | 曝光次数对恢复时间的放大上限 |
| `JitterSigma` | 0.2 | 对数正态随机扰动强度 |
| `DivWindow` | 6 | 多样性滑动窗口长度 |
| `DivTopicPenalty` | 0.7 | 窗口内每命中一个相同话题乘一次 |
| `DivTypePenalty` | 0.9 | 窗口内每出现一条同类型乘一次 |
| `ExploreEvery` / `ExploreSlot` | 8 / 5 | 每 8 个位置的第 6 位（下标 5）是探索位 |
| `ExploreMinRank` | 60 | 探索候选只从新鲜层第 60 名以后、用户从未曝光过的笔记中抽 |
| `AnonSeedBuckets` | 32 | 匿名首页种子桶数 |
| `AnonSeedRotate` | 10 min | 匿名种子桶轮换周期 |
| `AnonPageCacheTTL` | 60 s | 匿名分页响应缓存 |
| `PoolLocalCacheTTL` | 5 s | 进程内候选池 ID 列表缓存 |
| `FeatureCacheTTL` | 60 s | 进程内笔记特征（作者 / 类型 / 话题）缓存 |

`FeedCandidateLimit = 1000`（已有）保持不变。

## 4. 详细设计

### 4.1 曝光记录（seen）

**存储**：Redis ZSET `feed:seen:{uid}`

- member = 笔记 ID
- score = `lastSeenUnix * 16 + count`（count 取值 1–15，低 4 位存次数）。按 score 排序等价于按最后曝光时间排序，裁剪时自然删除最旧的。

**写入时机**：`ListForYou` 返回响应前，对本页**实际返回**的笔记 ID（已过拉黑过滤）调用一次 Lua 脚本：

```lua
-- KEYS[1] = feed:seen:{uid}
-- ARGV[1] = now(unix 秒)  ARGV[2] = resetAfter(秒)  ARGV[3] = maxSize  ARGV[4] = ttl(秒)  ARGV[5..] = noteIDs
local now, resetAfter = tonumber(ARGV[1]), tonumber(ARGV[2])
for i = 5, #ARGV do
  local cnt = 1
  local old = redis.call('ZSCORE', KEYS[1], ARGV[i])
  if old then
    old = tonumber(old)
    local ts, c = math.floor(old / 16), old % 16
    if now - ts <= resetAfter then cnt = math.min(c + 1, 15) end
  end
  redis.call('ZADD', KEYS[1], now * 16 + cnt, ARGV[i])
end
redis.call('ZREMRANGEBYRANK', KEYS[1], 0, -(tonumber(ARGV[3]) + 1))
redis.call('EXPIRE', KEYS[1], tonumber(ARGV[4]))
return 1
```

**读取**：构建会话时 `ZRANGE feed:seen:{uid} 0 -1 WITHSCORES` 一次性读出，解码成 `map[noteID]{lastSeen, count}`。

全局曝光计数 `StatsService.RecordImpressions` 保持不变（CTR 依赖它）。

### 4.2 曝光疲劳度

新文件 `internal/service/feed_fatigue.go`：

```text
Δt   = now - lastSeen
n    = min(count, FatigueCountCap)
τ_n  = FatigueTau × n
fatigue(Δt, n) = 1 - FatigueP × exp(-Δt / τ_n)      // 未曝光过 = 1
```

| Δt | n=1（τ=12h） | n≥4（τ=48h） |
| --- | --- | --- |
| 2h（冷却刚结束） | ×0.24 | ×0.14 |
| 6h | ×0.45 | ×0.21 |
| 12h | ×0.67 | ×0.30 |
| 24h | ×0.88 | ×0.45 |
| 48h | ×0.98 | ×0.67 |
| 96h | ×1.00 | ×0.88 |

含义：只看过一次的内容一天左右基本恢复；被反复曝光（说明多次刷到都没兴趣）的内容恢复更慢。惩罚是乘法而非过滤，所以没有新的高热内容时，旧内容会按恢复程度重新排上来。

### 4.3 会话快照

**存储**：

| Key | 类型 | 内容 | TTL |
| --- | --- | --- | --- |
| `feed:sess:{uid}:{sid}` | String | 快照笔记 ID，按顺序以 8 字节大端 uint64 打包（1000 条 = 8KB） | `SessionTTL`，读取时 `EXPIRE` 续期 |
| `feed:sess:last:{uid}` | String | 最近一次新建的 `sid` | `SessionReuseWindow` |

- `sid`：`crypto/rand` 生成 8 字节，hex 编码 16 位。key 带 `uid`，别人的游标在当前用户下天然查不到，无需额外鉴权。
- 读取一页：`GETRANGE key offset*8 (offset+limit)*8-1`，只读本页字节。
- 同一 Redis 事务中使用 `STRLEN` 取得快照长度，并通过 `EXPIRE` 续期。

**构建流程** `buildSession(ctx, uid, round)`：

1. `ensureFeedEngine` 后从全局 ZSET 取基础分 Top `FeedCandidateLimit`（复用现有代码）。
2. 读取笔记特征（作者 / 类型 / 话题），走进程内特征缓存（4.7）。
3. 读取个性化信号（复用现有方法）：关注作者、关注话题、类型偏好（含“不感兴趣”惩罚）、隐藏集合、拉黑作者。
4. 读取 seen（4.1）。
5. 过滤隐藏笔记和拉黑作者。
6. **分层**：
   - 冷却层：`Δt < CooldownWindow`。按 `lastSeen` 升序（最早看过的在前），同时间按基础分降序。
   - 新鲜层：其余笔记（未曝光或已出冷却期）。
7. 新鲜层打分：

   ```text
   score = personalizedScore(base, ...) × fatigue(Δt, n) × exp(JitterSigma × z)
   z ~ N(0, 1)，由会话种子 rand.New(rand.NewPCG(seed, uid)) 产生
   ```

8. 新鲜层按 score 降序排序，再做窗口贪心多样性重排（4.4），最后插入探索位（4.5）。
9. 快照 = 新鲜层 ++ 冷却层，写入 `feed:sess:{uid}:{sid}`，并 `SET feed:sess:last:{uid} sid EX 3`。

**请求处理** `ListForYou(ctx, cursorStr, limit, uid)`（登录用户）：

| 游标情况 | 处理 |
| --- | --- |
| 空 | `feed:sess:last:{uid}` 存在则复用该会话（offset=0）；否则 `buildSession(round=1)` |
| `u1.{sid}.{round}.{offset}` 且会话存在 | 按 offset 切片 |
| 会话已过期 / 不存在 | `buildSession(round)`，从 offset=0 返回。冷却期内的内容排到尾部；新鲜层不够一页时仍可能重复 |
| `u1.new.{round}.0`（续接标记） | `buildSession(round)` |
| 无法解析 / 旧格式 / 匿名游标 | 当作空游标处理，**不再返回 500** |
| `u1.new.1.0`（主动刷新） | 构建第 1 轮的新快照，绕过 3 秒复用 |

**next_cursor 计算**（`L` = 快照长度）：

- `offset + limit < L` → `u1.{sid}.{round}.{offset+limit}`
- 否则若 `round < SessionMaxRounds` → `u1.new.{round+1}.0`（下次请求构建新一轮；此时上一轮内容都在冷却层，新一轮自然从最早看过的内容开始）
- 否则 → `""`（前端显示“没有更多了”）
- 快照为空（站内无可见笔记）→ `""`

切片后的拉黑兜底过滤（`filterBlockedNotes`）和已删除笔记过滤（`GetByIDs` 的 published 条件）会让某页少于 `limit` 条，offset 仍按 `limit` 前进，不影响后续页。

### 4.4 多样性重排（重写 `feed_diversity.go`）

把“全池计数 + 指数惩罚 + 全局丢弃”改为**滑动窗口贪心**：只和最近 `DivWindow` 条已选内容比较，不丢弃任何笔记，只是往后推。

```text
输入: 按 score 降序的候选 cand[]
for 每个输出位置:
    window = 最近 DivWindow - 1 条已选
    best = nil
    for c in cand (按原始 score 降序):
        if c.score <= best.adjusted: break           // 后面的不可能更高，提前终止
        if c.author ∈ window.authors 且 c.author != 当前用户: continue   // 硬约束
        adjusted = c.score
                 × DivTopicPenalty ^ (c 与 window 相同话题数)
                 × DivTypePenalty  ^ (window 中与 c 同类型条数)
        if adjusted > best.adjusted: best = c
    if best == nil: best = cand[0]                    // 全部违反作者约束时放宽
    输出 best，从 cand 中移除
```

- 惩罚系数都 ≤ 1，候选按原始分降序，所以提前终止是精确的；实际每个位置只扫描少量候选，1000 条候选为毫秒级。
- 作者约束：同一作者在连续 6 条内最多 1 条（当前用户自己的笔记不受限）。去掉原来全池 `MaxPerAuthor=2` 的丢弃逻辑。
- 函数保持纯函数签名，便于单测：`diverseRank(cands []scoredFeedItem, p DiversityParams) []scoredFeedItem`，话题 / 类型直接从 `scoredFeedItem.Topics/Type` 读。

### 4.5 探索位

- 探索候选：新鲜层多样性重排后排名 ≥ `ExploreMinRank`、且**从未曝光过**（不在 seen 中）的笔记。
- 在新鲜层每 `ExploreEvery` 个位置的下标 `ExploreSlot` 处，从探索候选中按会话种子随机抽一条插入（从原位置移除）。
- 探索候选不足、新鲜层长度小于 `ExploreMinRank`，或移动会新增同作者窗口冲突时跳过。

作用：避免长期没有互动的笔记永远排在后面拿不到曝光（强者恒强）。

### 4.6 未登录用户：纯随机

匿名用户不存会话，用**确定性哈希排序 + 键集游标**，零服务端状态：

```text
h(id) = splitmix64(seed XOR id)
页内顺序 = 候选池中所有 h(id) > after 的笔记按 h 升序取前 limit 条
游标     = a1.{seed}.{round}.{after}       // after = 本页最后一条的 h（hex）
```

- 按哈希排序不依赖池中其他元素，期间新增或删除笔记不会打乱已有顺序，同轮不会重复；新进入候选池且排在游标前的笔记要等下一轮或重新进入。
- **首页种子**：从 `AnonSeedBuckets=32` 个种子中随机选一个，种子集合每 `AnonSeedRotate=10min` 轮换（`seed = mix(时间桶, 桶号)`）。对用户来说每次进入都是随机的，同时匿名页面只有有限种组合，可以缓存。
- **页面缓存**：`feed:anon:page:{seed}:{round}:{after}:{limit}` 缓存完整响应 JSON，TTL `AnonPageCacheTTL`。命中时不水合、不查库。缓存命中时依然调用 `RecordImpressions`（保持 CTR 统计口径）。
- **候选池**：进程内缓存全局 ZSET Top N 的 ID 列表，TTL `PoolLocalCacheTTL`，避免每个匿名请求都读 1000 个成员。
- **续接**：当前轮候选耗尽时（包括最后一页恰好满页），若 `round < SessionMaxRounds` 则 `next_cursor = a1.{mix(seed, round+1)}.{round+1}.0`，否则 `""`。
- 不做个性化、疲劳度、多样性重排，不写 seen。

### 4.7 性能与缓存调整

| 项 | 现状 | 调整 |
| --- | --- | --- |
| 首页整页缓存 `feed:foryou:raw:*` | 10s | **删除**。每次进入首页都需要新会话；3s 复用窗口兜底重复请求 |
| 翻页整页缓存 `feed:page:raw:*` | 10s | **删除**。游标包含 sid，基本不会二次命中；命中还会漏记曝光 |
| 用户排名缓存 `feed:user:{uid}:rank` | 10s | **删除**，由会话快照替代 |
| 新建会话时查库 | 每次 3 次批量查询（作者 / 类型 / 话题） | 新增进程内 `noteFeatureCache`（`map[noteID]{author, type, topics}` + TTL 60s，未命中批量回源），特征缓存命中时不查询这三类笔记特征；用户隐藏、拉黑等仍可能访问数据库 |
| `InvalidateFeedRawAll`（每发一条笔记 SCAN 全库） | worker 在笔记创建 / 删除时调用 | **删除调用及函数**。新会话会自然拿到新笔记 |
| `InvalidateFeedRawForUser` | 隐藏 / 拉黑 / 关注 / 取关时调用 | **删除调用及函数**。这些变化在下一个会话生效；当前会话内拉黑由响应期过滤兜底，隐藏的笔记本来就已经展示过 |

**容量估算**：

- seen：每个活跃用户最多 2000 条，约 100KB；绝大多数用户远小于这个量（实际不会超过“池大小 + 已删除笔记数”）。
- 会话：每个会话最多 8KB，30min 过期；3s 复用窗口限制了刷新频率，单用户通常 < 10 个活跃会话。

### 4.8 顺带修复：24–48h 笔记重算

`RescoreRecentNotes` 的时间窗从 `DecayFreezeHours`（24h）改为 `max(DecayFreezeHours, NewNoteBoostHours)`（48h），保证新内容保底分按时衰减。新鲜层的排序依赖它，否则 24–48h 的笔记会长期带着偏高的保底分。 [重算任务](../internal/service/feed_service.go) · [打分常量](../internal/service/feed_scorer.go)

### 4.9 游标协议

游标对客户端仍是不透明字符串，前端原样回传，不需要解析。

| 前缀 | 格式 | 用户 |
| --- | --- | --- |
| `u1` | `u1.{sid}.{round}.{offset}`，sid 为 16 位 hex 或 `new` | 登录 |
| `a1` | `a1.{seed}.{round}.{after}`，seed / after 为 hex | 匿名 |

编解码放在 [cursor.go](../internal/pkg/cursor/cursor.go)：`EncodeForYouCursor / ParseForYouCursor`。旧的 `EncodeScoreCursor / ParseScoreCursor` 在 For You 中不再使用；确认无其他引用后删除。

## 5. 代码改动清单

### 5.1 后端

| 文件 | 改动 |
| --- | --- |
| `internal/service/feed_params.go` | **新增**：第 3 节全部参数 |
| `internal/service/feed_fatigue.go` | **新增**：`fatigue()`、seen score 编解码 |
| `internal/service/feed_session.go` | **新增**：`buildSession`、`loadSessionPage`、分层、随机扰动、探索位、next_cursor 计算 |
| `internal/service/feed_anon.go` | **新增**：匿名哈希排序、种子桶、匿名页面缓存、进程内候选池缓存 |
| `internal/service/feed_feature_cache.go` | **新增**：进程内笔记特征缓存 |
| `internal/service/feed_diversity.go` | **重写**：窗口贪心（4.4） |
| `internal/service/feed_service.go` | `ListForYou` 改为按游标分派到会话 / 匿名路径，返回前记录曝光；删除 `getFeedPage` 中的排名缓存逻辑，构建部分迁到 `feed_session.go`；`Hide/UndoHide` 去掉 `InvalidateFeedRawForUser`；`RescoreRecentNotes` 时间窗改为 48h |
| `internal/cache/redis.go` | 新增 key：`FeedSeenKey`、`FeedSessionKey`、`FeedSessionLastKey`、`FeedAnonPageKey`；新增方法：`RecordFeedSeen`（Lua）、`GetFeedSeen`、`SetFeedSession`、`GetFeedSessionRange`（GETRANGE + EXPIRE）；删除 `FeedForYouRawKey`、`FeedPageRawKey`、`FeedUserRankKey` 及对应前缀函数、`InvalidateFeedRawAll`、`InvalidateFeedRawForUser` |
| `internal/pkg/cursor/cursor.go` | 新增 For You 游标编解码 |
| `internal/handler/feed_handler.go` | `foryou` 分支去掉整页字节缓存，直接调用 `ListForYou` |
| `cmd/worker/main.go` | `feedHandler` 去掉 `InvalidateFeedRawAll` / `InvalidateFeedRawForUser` 调用 |
| `internal/service/block_service.go`、`internal/service/user_service.go` | 去掉 `InvalidateFeedRawForUser` 调用 |

### 5.2 前端（`web/`）

会话化之后，**重新请求第一页就会换一批内容**，前端需要区分“进入首页”和“返回首页”。 [FeedPage](../web/src/pages/FeedPage.tsx) · [QueryClient 配置](../web/src/App.tsx)

| 场景 | 期望 | 改动 |
| --- | --- | --- |
| 从详情页 / 其他页返回首页 | 保留原列表和滚动位置 | `['feed', 'foryou']` 查询设置 `staleTime: Infinity`、`refetchOnMount: false`。目前全局 `staleTime` 为 20s，超时后返回首页会重新拉取所有页，导致列表被替换 |
| 打开网页 | 请求首页，允许 3 秒复用 | 无需改动 |
| 刷新浏览器 | 新会话 | 通过 Navigation Timing 识别刷新，使用主动刷新游标 |
| 已在首页时点击 Logo / 首页导航，或再次点击“推荐”标签 | 新会话，回到顶部 | 在首页链接和推荐标签中，当前已在推荐页时重置推荐查询并滚到顶部，使用 `u1.new.1.0` 请求新快照 |
| 离开首页超过 5 分钟后再进入 | 新会话 | 依赖 TanStack Query 默认 `gcTime`（5min）回收缓存，无需改动 |
| 点“不感兴趣”后撤销 | 恢复原卡片，不换列表 | 撤销时不再 `invalidateQueries(['feed'])`（会触发新会话、整列表被替换），改为把被移除的卡片插回原页原位置 |

`getNextPageParam` 中 `!cursors.includes(next)` 的保护逻辑保留。[demo server](../web/src/demo/server.ts) 需要确认不依赖游标格式。

### 5.3 文档

- [api.md](api.md) 和 [openapi.yaml](openapi.yaml)：更新 `GET /feed` 的 `foryou` 游标说明（不透明字符串；空游标 = 新会话；非法游标按空游标处理；`next_cursor` 为空表示本次浏览结束）。

## 6. 开发顺序

| 顺序 | 任务 | 交付 / 验收 |
| --- | --- | --- |
| 1 | 参数、游标编解码、Redis key 与方法（seen Lua、会话存取） | 单测 + Redis 集成测试通过，线上行为无变化 |
| 2 | 疲劳度函数、窗口贪心多样性、分层与探索位（纯函数） | 单测覆盖第 7.1 节用例 |
| 3 | 登录用户会话路径，替换 `ListForYou`；特征缓存 | 第 7.2 节登录场景通过 |
| 4 | 匿名纯随机路径与匿名页面缓存 | 第 7.2 节匿名场景通过 |
| 5 | 清理旧缓存与失效调用（handler、worker、block / user / hide） | 编译通过，`grep` 无旧 key 引用 |
| 6 | 48h 重算修复 | 单测：30h 笔记在重算后保底分下降 |
| 7 | 前端改动 | 第 7.3 节通过 |
| 8 | 文档更新、回归压测 | 与上一轮压测报告对比 |

### 6.1 上线开关

增加环境变量 `XFEED_FORYOU_V2`（默认开启，`=0` 时走旧逻辑），沿用现有 `XFEED_FOLLOWING_RAW_CACHE` 的做法。API 和 Worker 应使用相同的开关值。旧逻辑保留一个版本，稳定后删除。注意：开关为 `0` 时第 5 步删除的失效调用需要保留，因此第 5 步的删除推迟到开关移除时执行；开关期间只是让新路径不依赖它们。

旧 key（`feed:foryou:raw:*`、`feed:page:raw:*`、`feed:user:*:rank`）TTL 都是 10s，上线后自然过期，无需迁移。

## 7. 测试计划

### 7.1 单元测试

| 对象 | 用例 |
| --- | --- |
| `fatigue` | 未曝光 = 1；表 4.2 各点误差 < 0.01；count 超过上限按上限计算 |
| seen 编解码 | `ts*16+cnt` 往返；cnt 上限 15 |
| 游标 | `u1` / `a1` 往返；`new` 标记；旧格式、乱码、跨类型游标 → 视为空游标 |
| `diverseRank` | 连续 6 条内无同作者（自己除外）；所有输入都在输出中（不丢弃）；提前终止版本与暴力版本结果一致（随机数据对拍）；只有一个非当前用户作者时退化为原顺序 |
| 分层 | 冷却期内的笔记全部在新鲜层之后；冷却层按 lastSeen 升序 |
| 探索位 | 只插入未曝光且排名 ≥ 60 的笔记；候选不足时不插入 |
| 匿名排序 | 同种子逐页拉完整池无重复无遗漏；中途插入 / 删除笔记后继续翻页仍无重复；不同种子顺序不同 |
| next_cursor | 快照末尾 → `u1.new.{round+1}.0`；达到 `SessionMaxRounds` → `""`；空池 → `""` |

### 7.2 集成测试（Redis + MySQL）

| 场景 | 预期 |
| --- | --- |
| seen Lua | 首次 cnt=1；再次 cnt=2；超过 7 天再曝光重置为 1；超过 2000 条删除最旧的；TTL 被续期 |
| 登录：一次会话内滚动到底 | 所有返回的笔记 ID 无重复，总数 = 快照长度 |
| 登录：间隔 1 分钟进入首页两次（池 ≥ 2 页） | 两次第一页**无重叠**（第一次的已进入冷却层） |
| 登录：刷完整池后继续滚动 | 自动进入第 2 轮，最先出现的是最早曝光的笔记；第 3 轮结束后 `next_cursor` 为空 |
| 登录：会话过期后用旧游标翻页 | 返回 200 和新会话的内容；新鲜候选充足时不重复刚看过的内容 |
| 登录：3s 内连续请求两次首页 | 返回同一会话的第一页 |
| 登录：伪造他人 sid | 查不到会话，按新会话处理 |
| 登录：会话中拉黑某作者 | 后续页不再出现该作者 |
| 登录：发布新笔记后重新进入首页 | 新笔记出现在新会话中；进行中的会话不变 |
| 疲劳恢复 | 把某条笔记的 seen 时间改为 48h 前，新会话中它的排名与未曝光时基本一致 |
| 匿名：两次进入首页 | 大概率顺序不同（32 个种子桶）；同一游标重复请求命中页面缓存 |
| 匿名：曝光 | 不写 seen；全局曝光数正常增加 |

### 7.3 前端验收

- 首页滚动若干页 → 进入详情 → 返回：列表与滚动位置不变（等待超过 20s 再返回也不变）。
- 在首页点击 Logo：列表换成新内容并回到顶部。
- 刷新浏览器：使用主动刷新游标请求新批次。同一候选池较小时，内容可能重叠。
- “不感兴趣”后撤销：卡片回到原位置，其余卡片不变。

### 7.4 压测

使用前几轮压测相同的脚本与数据规模，重点对比：

- 登录用户首页（新会话构建）P50 / P99：没有整页缓存后这是主要新增成本，特征缓存命中后应控制在个位数毫秒级。
- 登录用户翻页：只做 GETRANGE + 水合，应不劣于现状。
- 匿名首页与翻页：页面缓存命中率、Redis QPS。
- Redis 内存：seen 与会话 key 的增长。

本地对照使用临时 MySQL 8.0 和 Redis 7，载入 612 条合成笔记、1083 个用户，与第六轮报告的数据规模一致。各场景并发 16，每版本 320 次 `GET /feed?type=foryou&limit=12` 请求。旧版和 V2 在本机各运行一个 API 进程，分别使用独立的 Redis 逻辑库。两版本共 2560 次请求均返回成功。

| 场景 | 旧版 P50 / P99（ms） | V2 P50 / P99（ms） | 旧版 / V2 Redis 命令数每秒 |
| --- | ---: | ---: | ---: |
| 登录首页，每次使用不同用户 | 80.02 / 374.22 | 51.40 / 110.88 | 52,915 / 18,324 |
| 登录翻页 | 13.83 / 35.83 | 12.66 / 25.70 | 22,890 / 55,460 |
| 匿名首页 | 3.23 / 52.23 | 4.59 / 22.49 | 39,019 / 36,477 |
| 匿名翻页，预热同一批游标 | 3.59 / 10.54 | 4.13 / 11.46 | 3,239 / 45,721 |

V2 的匿名首页返回了 32 个不同种子游标。命中匿名页面缓存仍记录曝光，因此 Redis 命令数高于旧版。这次并发下 V2 的登录首页延迟高于个位数毫秒目标。Redis 的全实例内存在依次跑完两个版本时分别为 12.50 MiB 和 15.51 MiB，其中含两个逻辑库及公共开销。第六轮是线上混合流量测试，这组本地结果只用于两个版本之间的同环境比较。

## 8. 风险与后续

| 风险 | 说明 / 应对 |
| --- | --- |
| 首页无整页缓存后登录请求成本上升 | 特征缓存 + 3s 复用窗口；压测不达标时可考虑把个性化信号（关注集合、类型偏好等）合并为每用户一次 pipeline 读取 |
| 预加载的页也算曝光 | 产品已确认“出现在响应中即曝光”。前端是滚动到底部附近才加载下一页，偏差有限 |
| `buildFeedResponse` 每次都查话题名 | 现状由整页缓存掩盖。删除整页缓存后登录请求每页都会查一次 `ListTopicsByNoteIDs`；压测如有瓶颈，把话题名放进 `FeedNoteKey` 缓存 |
| 多标签页同时浏览 | 各自独立会话，互不影响；曝光记录共享，后打开的标签页会避开前一个标签页刚看过的内容（符合预期） |
| 超级热门老内容回来得比冷门新内容早 | 疲劳度是乘法，基础分差距足够大时会出现；这是“软去重”的预期行为。如需更强的去重，可调大 `CooldownWindow` 或 `FatigueP` |
| 后续可做 | 区分“曝光未点击”和“点开阅读”（`note_view_history` 已有阅读记录）设置不同的疲劳度；把参数接入 `configs/config.yaml` |
