# 话题广场开发文档

| 项目 | 约定 |
| --- | --- |
| 版本 | V1 |
| 后端 | `XFeedSystem`，Go / Gin / MySQL / Redis |
| 前端 | `xfeed-discover-page-source`，React / TypeScript |
| 配套文档 | [话题广场需求文档](topic-square-prd.md) |

## 1. 本期要写的代码

**话题广场 V1 可复用现有 6 个接口。** 主要工作是 React 前端的话题接口封装、发现页热门区、话题搜索和详情、个人中心的「我关注的话题」。详情从站内列表打开，标题和笔记数来自所选列表项。登录用户通过 `GET /me/topics` 查询关注状态。

| 顺序 | 任务 | 交付 |
| --- | --- | --- |
| 1 | 封装已有接口 | 增加 `Topic` 类型和 `src/services/topics.ts` |
| 2 | 接入发现页和话题广场 | 热门列表、按名称搜索，点击话题打开详情 |
| 3 | 接入话题详情 | 话题头部、笔记列表、分页、登录和关注 |
| 4 | 接入个人中心 | 展示当前账号关注的话题，操作后同步更新 |
| 5 | 后端联调 | 验证话题 Feed 的拉黑过滤、分页及关注后的推荐加权，规范见第 4 节 |

## 2. 已有 API 契约

路径相对于 API 根路径。Gin 直连默认是 `http://localhost:8000`，前端的 `VITE_API_BASE_URL` 默认是 `/api`，传给 `request` 的路径从 `/topics/...` 或 `/me/topics` 开始。 [路由](../internal/routers/routers.go) · [Handler](../internal/handler/topic_handler.go)

| 方法与路径 | 鉴权 | 请求参数 | 成功响应中的 `data` |
| --- | --- | --- | --- |
| `GET /topics/hot` | 公开 | `limit` 可选，1–50，默认 20 | `Topic[]` |
| `GET /topics/suggest` | 公开 | `q` 必填，`limit` 可选，1–20，默认 10 | `Topic[]` |
| `GET /topics/{id}/feed` | 可选 JWT | `id` 为正整数，`limit` 可选，1–50，默认 10，`cursor` 可选 | `{items: FeedItem[], next_cursor: string}` |
| `POST /topics/{id}/follow` | 必须登录 | `id` 为正整数，空请求体 | 成功体只有 `code` 和 `message` |
| `DELETE /topics/{id}/follow` | 必须登录 | `id` 为正整数，空请求体 | 成功体只有 `code` 和 `message` |
| `GET /me/topics` | 必须登录 | 无查询参数 | `Topic[]` |

### 2.1 热门、搜索和关注列表

`Topic` 的字段是 `id`（数字）、`name`（字符串）、`note_count`（数字）和 `created_at`（话题创建时间）。三个列表接口使用同一结构。

```json
{
  "code": 0,
  "message": "ok",
  "data": [{"id": 12, "name": "咖啡", "note_count": 89, "created_at": "2026-11-01T10:00:00Z"}]
}
```

- 热门和搜索按 `note_count DESC, id ASC` 排序。`limit` 缺省、非法或越界时 Handler 使用默认值。热门缓存命中时当前可能返回超过 `limit` 的条目，前端展示前 10 条或前 50 条。
- 搜索使用话题名包含匹配。前端去首尾空白并去掉一个开头的 `#`，再通过 `URLSearchParams` 编码。清空后恢复热门。空查询在后端返回 `HTTP 400 / code 4003`。
- `GET /me/topics` 按关系创建时间倒序返回完整列表。列表项的 `created_at` 是话题创建时间。前端按返回顺序展示，以账号为粒度维护列表，同一份数据用于个人中心和详情中的关注状态。 [查询实现](../internal/repo/topic_repo.go)

### 2.2 话题笔记分页

`GET /topics/12/feed?limit=10` 读取首页。下一页传入上一页返回的 `cursor`，例如 `GET /topics/12/feed?limit=10&cursor=1795852800000000000_301`。

```json
{
  "code": 0,
  "message": "ok",
  "data": {
    "items": [{
      "id": 301,
      "author_id": 7,
      "author": {"id": 7, "username": "alice", "avatar_url": ""},
      "title": "周末咖啡店记录",
      "content": "安静，适合阅读。",
      "images": ["https://cdn.example.com/cover.jpg"],
      "type": 1,
      "video_url": "",
      "topics": ["咖啡"],
      "published_at": "2026-11-28T08:00:00Z"
    }],
    "next_cursor": "1795852800000000000_301"
  }
}
```

- 排序按 `published_at DESC, id DESC`。游标格式为 `<Unix 纳秒>_<笔记 ID>`，客户端整串透传。`next_cursor` 为空则停止翻页。
- 现有实现会为非空页返回游标，末页可能多请求一次空页。前端按返回游标判断是否继续。过滤导致的提前结束属于第 4 节的后端修正。
- `content` 是摘要，点击卡片用现有 `GET /notes/{id}` 读取正文。`topics` 可能为 `null`，前端显示时按空数组处理。话题 Feed 响应提供笔记和游标，头部使用入口传入的 `Topic`。 [响应模型](../internal/model/feed.go) · [游标实现](../internal/pkg/cursor/cursor.go)

### 2.3 关注与错误处理

- 两个写接口都用 `Authorization: Bearer <token>`，用户 ID 由后端解析。成功均返回 `HTTP 200` 和 `{"code":0,"message":"ok"}`。关注复用数据库唯一键，取消关注允许重复调用。已有环境需确认执行过 `013_topic_follows.sql`。 [迁移](../migrations/013_topic_follows.sql)
- 写入成功后更新详情状态及当前账号的关注列表。初次进入或重新打开时根据 `GET /me/topics` 确认状态。失败时保留原状态，允许重试。
- JWT 中间件返回的 `401` 可能只有 `message`。前端依据 HTTP 状态处理登录。当前 Feed 非法 ID 为 `400 / 4002`，游标解析失败为 `500 / 5003`。关注写接口的非法 ID 为 `400 / 4000`，关注不存在的话题为 `400 / 4002`。未知话题的 Feed 也可能返回 `200` 和空列表。 [JWT 中间件](../internal/middleware/jwt.go) · [话题 Handler](../internal/handler/topic_handler.go)

## 3. 前端接入

- `src/services/topics.ts` 调用现有 `request`，提供热门列表、搜索、话题 Feed、关注、取消关注及关注列表六个方法。类型复用 `FeedItem`，补充 `Topic`。
- 移动端和桌面端入口分别在 `src/App.tsx` 和 `src/App.pc.tsx`。发现页、话题搜索和个人中心向同一个详情组件传入 `Topic`。返回时保留入口的搜索词与滚动位置。
- 详情复用 `FeedCard`、`ArticleDetailSheet` 和 `AuthSheet`。游标与列表按话题 ID 和登录身份维护，切换话题或账号时丢弃旧请求结果。登录成功后刷新列表和关注状态。
- 写请求执行期间禁用关注按钮。翻页失败保留已显示的笔记和游标。搜索防抖约 250 毫秒，取消或忽略过期请求。

## 4. 后端联调

| 项目 | 当前代码 | 修正与验收 |
| --- | --- | --- |
| 话题 Feed 的拉黑与分页 | 话题页响应缓存对所有身份共用。登录过滤在 SQL 截断后执行，其拉黑列表查询缺少当前用户条件 | 游客复用响应缓存。登录请求按当前用户排除双向拉黑，在分页前过滤。预热游客缓存后用不同拉黑关系的两个账号访问，再验证首批候选全部被拉黑时仍能返回后面的可见笔记 |
| 推荐话题偏好 | Redis 中缺少用户对应的 Set 时可能被直接读成空集合。关注后缺少推荐缓存失效 | 区分缓存未命中和已知空列表，未命中时查 MySQL。关注和取消关注后清除该用户的话题偏好、推荐页和排名缓存。预热缓存后测试候选笔记加权随关注状态变化 |
| 热门条数 | 命中 Redis 时直接返回缓存的整批话题 | 前端切片即可满足展示要求。如修复接口，命中后按 `limit` 截断，预热 50 条后验证 `limit=1` |

话题 Feed 可在现有查询中用带当前用户 ID 的 `NOT EXISTS` 条件过滤双向拉黑，再按发布时间及 ID 取数。游客和登录请求都设置 `Cache-Control: private, no-store` 防止 HTTP 共享缓存跨身份复用，游客响应仍可使用内部 Redis 缓存。涉及分页时按现有游标协议增加回归用例。 [话题查询](../internal/repo/feed_repo.go) · [拉黑查询](../internal/repo/block_repo.go) · [推荐读取](../internal/service/feed_service.go) · [缓存方法](../internal/cache/redis.go)

## 5. 独立话题链接的备选接口

支持站外分享或通过 ID 直接打开详情时，可新增 `GET /topics/{id}`。使用可选 JWT，存在时返回 `200` 和 `data: {topic: Topic, is_followed: boolean}`。匿名时 `is_followed` 为 `false`。无效 ID 返回 `400`，查无话题返回 `404`。可复用 `GetByID` 和 `IsTopicFollowed`。 [已有 Repo 方法](../internal/repo/topic_repo.go)

## 6. 本地联调

命令中的话题 ID 和 Token 使用联调环境中的真实值。关注和取消关注会写入当前用户的关注关系。

```bash
curl -i 'http://localhost:8000/topics/hot?limit=10'
curl -i 'http://localhost:8000/topics/suggest?q=%E5%92%96%E5%95%A1'
curl -i 'http://localhost:8000/topics/12/feed?limit=10'
curl -i -H 'Authorization: Bearer <token>' 'http://localhost:8000/me/topics'
curl -i -X POST -H 'Authorization: Bearer <token>' 'http://localhost:8000/topics/12/follow'
curl -i -X DELETE -H 'Authorization: Bearer <token>' 'http://localhost:8000/topics/12/follow'
```

按需求文档的 P01–P11 核对移动端和桌面端。接口联调覆盖空列表、分页、无 Token 写请求、重复关注及不同账号的关注和拉黑隔离。补录 6 个现有路径及响应示例时，可使用现有 [OpenAPI 文件](openapi.yaml)。
