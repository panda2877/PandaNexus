# Emby 媒体库幂等 ensure（BR-5 #7）

| 项 | 内容 |
|---|---|
| 状态 | 🟩 已实现（CLI + 单元测试；待父线程部署到 xibei16g 后只读验证） |
| 关联 | [BR-5 媒体库与播放入口](br-05-library-playback.md)（§6.1、§16 #7）、[BR-8 Emby API 只读实测](br-08-emby-api-probe.md)、[BR-8 不变量守护](br-08-invariant-guard.md) |
| 代码 | `internal/embyclient/libraries.go`、`internal/embyclient/ensure.go`、`cmd/pandanexus/emby.go` |
| 目标实例 | Emby **4.10.3.0**（xibei16g，`127.0.0.1:8096`） |

## 1. 背景

- 线上 Emby 需有**两个媒体库**：`电影`（`movies`，`/media/电影`）与 `电视剧`（`tvshows`，`/media/电视剧`）。
- 2026-12-30 实测发现：此前只有电影库，剧集落在 `/media/电视剧` 没被扫到（条目数停在 17）；补建电视剧库后为 Series 1 + Episode 181 + Movie 1。
- 迁移盒子时需要**重建**这两个库。建库是配置动作，必须可重复执行且不破坏 INV-1（不刮削）。

## 2. Emby 4.10 建库端点：request body 形态与实测注意事项

### 2.1 端点

| 动作 | 方法与路径 | 鉴权 | 说明 |
|---|---|---|---|
| 列库 | `GET /Library/VirtualFolders` | `X-Emby-Token` 头 | 返回 `[]{Name, CollectionType, Locations, ItemId, Guid, LibraryOptions}` |
| 建库 | `POST /Library/VirtualFolders` | `X-Emby-Token` 头 | **必须用 request body**；成功通常返回 `204` |

### 2.2 建库 request body（实测可用形态）

```json
{
  "Name": "电视剧",
  "CollectionType": "tvshows",
  "RefreshLibrary": true,
  "Paths": ["/media/电视剧"],
  "LibraryOptions": {
    "EnableRealtimeMonitor": false,
    "SaveLocalMetadata": false,
    "DownloadImagesInAdvance": false,
    "EnableChapterImageExtraction": false,
    "ExtractChapterImagesDuringLibraryScan": false,
    "AutomaticRefreshIntervalDays": 0,
    "PlaceholderMetadataRefreshIntervalDays": 0,
    "MetadataSavers": [],
    "DisabledLocalMetadataReaders": [],
    "TypeOptions": []
  }
}
```

### 2.3 实测踩坑（务必遵守）

1. **query 参数会被静默忽略**：用 `?collectionType=tvshows&paths=...` 会被当成默认 `movies` 建出错误类型的库（实测踩坑后已删除重建）。建库参数一律放 JSON body，`Content-Type: application/json`。
2. **body 里路径字段叫 `Paths`，不是 `Locations`**：GET 返回的字段是 `Locations`，POST body 用 `Paths`。
3. **`CollectionType` 取值**：电影 `movies`、电视剧 `tvshows`（大小写敏感）。
4. **`LibraryOptions` 守住 INV-1**：新库选项应复制既有电影库并**清空刮削 / 写回 / 实时监视**：
   - `TypeOptions[].MetadataFetchers`、`ImageFetchers`（及对应 `*Order`）清空为 `[]`；
   - `MetadataSavers=[]`、`SaveLocalMetadata=false`、`DownloadImagesInAdvance=false`；
   - `EnableRealtimeMonitor=false`、`AutomaticRefreshIntervalDays=0`、`PlaceholderMetadataRefreshIntervalDays=0`；
   - `EnableChapterImageExtraction=false`、`ExtractChapterImagesDuringLibraryScan=false`；
   - `DisabledLocalMetadataReaders=[]`（保持本地 NFO / 图片读取开启，消费 BR-4 产物）。
   `ensure` 实现里由 `embyclient.SanitizeLibraryOptions` 统一处理；没有模板库时使用同上的安全最小默认值。
5. **凭据安全**：`emby.api_key` 只放在 `X-Emby-Token` 请求头，不放 query 参数、不落日志；错误文本里的 key 由客户端 `scrub` 打码为 `***`。

## 3. 电影 / 电视剧两库定义

| Name | CollectionType | Location（`emby.media_mount` 默认 `/media`） |
|---|---|---|
| 电影 | `movies` | `/media/电影` |
| 电视剧 | `tvshows` | `/media/电视剧` |

- 路径由 `emby.media_mount`（默认 `/media`，可由 `--media-mount` 覆盖）拼上 `电影` / `电视剧`，与 BR-3 分类目录、BR-5 §2.2 路径规则一致。
- 与 BR-4/BR-5 的 `.strm` + nfo + 图片共用同一套本地媒体库目录（Emby 容器内挂载为 `/media`）。

## 4. 幂等 ensure 用法

```bash
# 只读检查 + 只建缺失的库（默认读 /opt/pandanexus/config.yaml）
pandanexus emby --config /opt/pandanexus/config.yaml --action ensure-libraries

# 演练：只报告将做什么，不写入
pandanexus emby --config /opt/pandanexus/config.yaml --action ensure-libraries --dry-run

# 挂载前缀不同（例如迁移后 emby.media_mount 有变）时显式覆盖
pandanexus emby --config /opt/pandanexus/config.yaml --action ensure-libraries --media-mount /media
```

行为：

| 已存在状态 | 动作 | 输出标记 |
|---|---|---|
| 同名 + 同 `CollectionType` + `Locations` 含期望路径 | 跳过（不写） | `existing` |
| 缺失 | `POST /Library/VirtualFolders`（body 建库，`RefreshLibrary=true`） | `created` |
| 缺失且 `--dry-run` | 不写 | `skipped` |
| 同名但类型或路径不一致 | **报错且不新建**（避免建出重名错库） | 非 0 退出 |

- 重复执行幂等：第二次执行两个库都应输出 `existing`，且不再发 `POST`。
- 输出为人类可读逐行结果：`<action> <Name> (<CollectionType>) <Location>`。

## 5. 迁移时重建步骤（供父线程部署后执行）

> 前提：目标 Emby 已挂载媒体目录（容器内 `/media`），且 `config.yaml` 的 `emby.base_url` / `emby.api_key` 有效。
> `emby.api_key` 口径见 [deploy/README.md](../../deploy/README.md)「Emby API Key 口径」；**不把密钥写进命令历史或文档**。

1. （只读）确认当前库列表：
   ```bash
   ssh xibei16g 'curl -sS -H "X-Emby-Token: $(grep -E "^[[:space:]]*api_key:" /opt/pandanexus/config.yaml | awk "{print \$2}")" http://127.0.0.1:8096/Library/VirtualFolders'
   ```
2. 先演练：
   ```bash
   ssh xibei16g 'sudo -u pandanexus /opt/pandanexus/bin/pandanexus emby --config /opt/pandanexus/config.yaml --action ensure-libraries --dry-run'
   ```
3. 正式 ensure（只建缺失库；已有则 existing）：
   ```bash
   ssh xibei16g 'sudo -u pandanexus /opt/pandanexus/bin/pandanexus emby --config /opt/pandanexus/config.yaml --action ensure-libraries'
   ```
4. 重复执行一次确认幂等（应全部 `existing`）：
   ```bash
   ssh xibei16g 'sudo -u pandanexus /opt/pandanexus/bin/pandanexus emby --config /opt/pandanexus/config.yaml --action ensure-libraries'
   ```
5. 若新库刚建好需要等扫描完成；必要时用中枢既有 `emby.library_refresh` 路径触发刷新（或等 Emby 扫描结束）。
6. 回填 `docs/todo.md` 与 BR-5 §16 #7（由父线程统一处理）。

## 6. 验收（只读核对）

1. **`GET /Library/VirtualFolders` 可核对两库**：
   - `电影`：`CollectionType=movies`、`Locations=["/media/电影"]`；
   - `电视剧`：`CollectionType=tvshows`、`Locations=["/media/电视剧"]`；
   - 两库 `LibraryOptions` 的 `TypeOptions[].MetadataFetchers/ImageFetchers` 为空、`MetadataSavers` 为空、`EnableRealtimeMonitor=false`（INV-1 安全值）。
2. **Emby `/Items` 能看到条目**：
   - `GET /Items?Recursive=true&IncludeItemTypes=Movie,Series,Episode&Fields=Path`（带 `X-Emby-Token`）应能返回 `Movie` / `Series` / `Episode`（xibei16g 现网基线为 Movie 1 + Series 1 + Episode 181；重建/迁移后按实际入库数量核对）。
   - 若某类型为 0：先确认媒体目录里对应 `.strm` 存在、再触发一次库刷新后复查。
3. **不变量回归**：`pandanexus guard check` 的 INV-1~4 应全部 `ok`（或与部署前基线一致），新库不得引入刮削/转码配置。
4. **幂等回归**：再执行一次 `emby --action ensure-libraries`，输出应全为 `existing`、无 `POST`。

## 7. 单元测试覆盖

`internal/embyclient/libraries_test.go`（`httptest` 假 Emby）覆盖：

- 列库：`GET /Library/VirtualFolders` + `X-Emby-Token` 头 + 无 query 密钥 + JSON 解析 + 非 2xx 打码 + 空 `base_url` 报错；
- 建库：`POST` 走 JSON body（`Name/CollectionType/Paths/RefreshLibrary/LibraryOptions`）、Content-Type、不把参数放 query、参数校验；
- ensure：缺失创建 / 已存在跳过 / 重复执行幂等（不重复 POST）/ dry-run 不写 / 同名不同类型或路径报错且不写 / 新库选项清空刮削与实时监视。
