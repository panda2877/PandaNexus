# BR-2 网盘资源转存与跨盘复制 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | 🟩 115/夸克适配器与跨盘全链路已真机跑通（2026-12-28）；限速数值（V-4/V-6）已压测（2026-12-29/31），目录型跨盘空目录子任务已实现（2026-12-31） |
| 业务需求 | [BR-2 转存与跨盘复制](../requirements/v2.md#br-2-网盘资源转存与跨盘复制) |
| 相关议题 | T-3.1 115 客户端、T-3.2 夸克客户端、T-3.3 跨盘复制路径、T-2.4 幂等键、T-2.5 网盘限速、T-3.7 搜盘联动 |
| 前置验证 | V-4 跨盘复制可行且稳定、V-6 鉴权态可维持 |
| 阻塞于 | —（无；M-2/M-3/M-4/V-4/V-6 已真机实测，见下方章节） |

## 业务约束（不可违反）

- BR-R1 115 风控优先：任何功能都不得以触发风控为代价
- BR-2.1 / BR-2.2 115 与夸克账号接入，凭据集中保管，鉴权失效可发现并提示重新授权
- BR-2.3 分享转存到 115 待整理目录，记录状态、耗时、失败原因
- BR-2.4 夸克→115 跨盘复制，支持单文件与目录，记录进度、失败原因
- BR-2.5 / BR-R2 幂等：重复提交不产生重复文件
- BR-2.6 失败可重试，重试不触发风控
- BR-2.8 跨盘复制失败不阻塞其余任务
- 验收：BR-A2 分享转存成功率 ≥99%、BR-A3 跨盘复制成功率 ≥95%
- BR-R5 凭据不落明文

## 技术方案

### 1. 账号与凭据（决策：Cookie）

- 115 与夸克均按现状用 **Cookie** 接入（用户确认），不引入开放平台申请。
- 凭据集中存中枢，**加密存储**（本机密钥文件 + AES-GCM），不写日志、不进明文配置快照（BR-R5）。
- 鉴权失效检测：任意请求返回未登录 / 验证码页 / 风控页 → 标记 `auth_invalid`，任务失败原因写明「需重新授权」，并在中枢提示；**不自动重登、不自动重试**。
- 凭据可手动更新（页面或 CLI）。

### 2. 接口层（隔离业务与接口变更）

- 两个客户端适配器：`p115`、`quark`；接口改版只改适配器，业务层不动。
- `p115` 需要的能力：目录列表、创建目录、**接收分享并转存到指定目录**、文件分片上传、删除、任务状态查询、**获取文件播放直链**（供 BR-5 `.strm` 生成与续期；端点与所需文件标识由 M-2 / M-6 实测确认）。
- `quark` 需要的能力：转存分享到指定目录、目录列表、**获取下载直链**、删除。
- 全部走 Cookie 的 Web 端接口，具体端点与参数在实测阶段确认（见未决问题）。

### 3. 分享转存到 115（BR-2.3）

```
输入 share_url(含提取码)
  → 规范化 share_url 计算幂等键 (share_url_norm, target_dir)
  → 查 transfer_record：已 done → 直接返回既有结果
  → 取分享详情（文件清单）
  → 查 115 目标「待整理目录」是否已有同名项 → 有则标 skipped
  → 调 115 转存接口
  → 低频轮询任务状态（指数退避，间隔 ≥2s）
  → 校验目标目录存在 → done
```

- 记录：状态、耗时、失败原因（原始错误码/文本落库存档方便事后归因）。

### 4. 夸克→115 跨盘复制（BR-2.4，决策：夸克只做中转）

115 没有跨盘复制接口，只能走「下载流 → 上传 115」：

```
夸克分享 → 转存到夸克临时目录 → 遍历文件
  每个文件 = 独立子任务：
    取夸克下载直链 → 流式下载 → 分片上传 115 → 校验大小/完整性 → 记录
  子任务失败只标该文件，不影响其他文件与批次（BR-2.8）
  批次 done 后清理夸克侧临时副本（清理失败留记录，不算批次失败）
```

- **断点续传**：下载分片进度落库（`uploaded_parts`）；115 极简上传路径（≤5GiB，单请求提交完整内容）不支持按片续传，重试时整文件重传（见结论 D-8）。
- 夸克侧只做中转，不作为可播放源（未决业务问题 5 已定），media 索引只在 115。

### 5. 幂等（BR-2.5 / BR-R2）

- `idem_key = hash(share_url_norm + target_dir)`，重复提交返回已有任务，不新建。
- 跨盘复制：以 115 目标路径 + 文件大小查重，已存在则跳过。
- 验收口径对应业务：同一分享链接提交两次，115 上只出现一份；中断重试后只留一份完整文件。

### 6. 限速与风控（BR-2.7 / BR-R1）

> 数值来源：第三方社区（115master request-control.md、MovieClaw cloud-storage-115.md、driver115）2026-11 实测口径，**非 115 官方阈值**。

- **全局单并发 worker** 执行网盘写操作（上传/转存/删除）；只读（列目录等）并发上限默认 **1**（同时在途仅 1）。
- 请求间隔：只读业务 `min_read_gap_ms=1000`（≤1 req/s）；写操作 `min_write_gap_ms=3000`（相邻写 ≥3s）；均带 +0~50% 随机抖动。
- 任务失败退避：1 / 2 / 4 / 8 分钟，达 `max_attempts` 转人工。
- **写操作（转存/上传/删除）失败不自动重试**：写入结果未知，先核对远端再由人工 `Retry`（`Failure.Write=true` 标记）。
- **风控信号**（`ClassifyError`）：HTTP 429 / 405（WAF）/ 418、业务码 590075 / 770004、“风控/频繁/稍后再试”；
  **鉴权失效**：HTTP 401、业务码 99 / 990001 / 401 / 911（滑块/人工验证码）、响应提未登录/验证码；
  普通 403 不直接判鉴权失效（CDN 不带 cookie 回 403 不代表登录态失效）。
- **风控响应 → 立即停该账号所有任务**（任务落 `rate_limited`，凭据标 `rate_limited`），并在 `account_cooldown` 表持久化冷却：
  阶梯 **60s → 5min → 15min → 30min** 升级，冷却未到期该账号所有任务跳过（不消耗 attempts），到期自动恢复 `ok`；
  下一次成功任务清除升级档位；人工 `UnblockAccount`/重新绑定也清除。进程重启不清零。
- **夜间执行窗口（`transfer.night_window` + `transfer.night_window_tz`，可选，默认空=不限制）**：`HH:MM-HH:MM`（支持跨午夜如 `23:00-06:00`），按 `night_window_tz`（IANA 名，如 `Asia/Shanghai`；空=服务器本地时区；**服务器为 UTC 时必须指定**）判定；窗口外 worker 不启动新任务（任务留 `pending`，到点自动开始）；**窗口只在任务开始前检查**——已启动的任务不中途打断、会跑完（跨出窗口边界后不再启动下一个任务）；页面 `/transfers` 显示窗口与暂停状态，启动日志打印窗口与判定时区。xibei16g 系统时区已设 `Asia/Shanghai`，线上配置 `night_window: "02:00-08:00"` + `night_window_tz: "Asia/Shanghai"`（北京时间 02:00-08:00 执行，其余时间暂停启动新任务）。实现：`internal/transfer/window.go`（`ParseNightWindow` / `ParseNightWindowIn` / `NightWindow.Contains`，`cmd/pandanexus/main.go` 内嵌 `time/tzdata`），`Service.InNightWindow()`，校验在 `internal/config/config.go:Validate`。
- 数值已由 V-4 / V-6 实测回填（见「M-4 / V-4 / V-6 限速实测」）——默认值保守保留余量。

### 7. 任务状态机

```
pending → resolving → transferring → verifying → done
                                   ↘ failed（可重试）
                                   ↘ auth_invalid（需人工重新授权）
                                   ↘ rate_limited（暂停，人工恢复）
```

- 状态全部落库，进程重启后从库恢复，不用内存队列。
- 失败子任务可单独重试。

### 8. 与 BR-1 联动

- BR-1 结果页「转存」→ `POST /api/v1/transfers {share_url, target_dir}`。
- BR-2 只保证落到「待整理目录」；整理与分类归 BR-3，两者不耦合。

### 9. 存储对象

| 对象 | 用途 |
|---|---|
| `credential` | 加密的 Cookie（115 / 夸克），带状态与最近校验时间 |
| `transfer_task` | 任务主表：idem_key、kind、state、source_url、target_dir、耗时、失败原因 |
| `transfer_subtask` | 跨盘复制的单文件子任务：文件路径、大小、分片进度、状态 |
| `transfer_record` | 幂等记录：idem_key → 结果 |

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 夸克定位 | 只做中转 / 可作播放源 | **只做中转** | 用户决定；与访谈第 5 轮一致，精简播放路径 |
| 接入方式 | Cookie / 开放平台 API | **Cookie** | 用户现状即 Cookie，不引入申请流程 |
| 跨盘路径 | 夸克下载流再上传 / 115 侧直接接口 | **夸克下载流 → 分片上传 115** | 115 无跨盘复制接口 |
| 幂等键 | 仅 share_url / (share_url, target_dir) | **(share_url_norm, target_dir)** | 同链接可指向不同目标目录 |
| 风控应对 | 自动重试 / 立即停 | **立即停该账号任务并标记** | BR-R1 风控不可逆，宁停不赌 |

## 未决问题

- [x] 115 Cookie 接口清单实测（转存接口、上传端点、目录列表返回结构）—— 2026-12-28 完成，结论见下方「M-2 实测结论」
- [x] 夸克 Cookie 接口清单实测（转存、下载直链有效期）—— 2026-12-28 完成，结论见下方「M-3 实测结论」
- [x] 限速数值（全局间隔、并发、退避上限）→ V-4 / V-6 实测后填（2026-12-29/31，见「M-4 / V-4 / V-6 限速实测」）
- [x] 分片大小实测（建议 4–8 MB 起步）→ 4.0 分片 `8MiB` 实测（10MiB/700MiB/6GiB，2/88/768 片均通过），`part_size_mb=4` 仅用于下载分片/进度

## 风险

- 接口非官方，改版即中断（靠适配器隔离）
- 115 风控无错误码且不可逆（靠限速 + 立即停）
- 跨盘大文件慢且易中断（靠断点续传 + 幂等）
- Cookie 过期（靠 auth_invalid 状态 + 提示重新授权）

## 落地状态（2026-12-28）

| 项 | 状态 | 位置 |
|---|---|---|
| 适配器契约（P115/Quark/Downloader + 失败分类 Failure） | ✅ | `internal/transfer/adapters.go` |
| 凭据加密保管（AES-GCM + 本机密钥，`credential` 表） | ✅ | `internal/transfer/credential.go` |
| 幂等键 `sha256(share_url_norm + "|" + target_dir)`、链接规范化（去 www/尾斜杠/fragment、提取码归一） | ✅ | `internal/transfer/service.go: NormalizeShareURL / IdemKey / Submit` |
| 任务状态机（pending/resolving/transferring/verifying/done/skipped/failed/auth_invalid/rate_limited） | ✅（新增 `skipped`） | `internal/store/ext.go`、`internal/transfer/service.go: processOne` |
| 全局单写 worker（任务级锁 + 单并发写限流 + 只读并发上限 + 任务级指数退避） | ✅ | `internal/transfer/service.go: Loop/RunOnce/doWrite/doRead/retryDue` |
| 风控 / 鉴权失效行为（429/405/418/590075/770004/911/990001 → 停该账号；冷却阶梯 60s→5m→15m→30m 持久化；人工 `Retry`/`UnblockAccount` 恢复） | ✅ | `internal/transfer/service.go`、`internal/transfer/adapters.go`、`internal/store/ext.go` |
| 分享转存流程（取清单 → 目标目录查重（名称+大小，全已存在 → skipped）→ 转存 → 列目录校验） | ✅ | `internal/transfer/service.go: runShare` |
| 跨盘复制（夸克转存 → 子任务 → 分片下载 → 管道整文件上传 115 → 校验大小 → 清理中转目录；下载进度落库） | ✅ | `internal/transfer/service.go: runCrossPan/transferFile` |
| HTTP 分片下载器（Range 分片、不支持 Range 视为失败） | ✅ | `internal/transfer/download.go` |
| 115 适配器：`List`（路径逐级解析 cid）、`VerifyUpload`（目录列表比对大小） | ✅ 真实实现 | `internal/transfer/p115_adapter.go` |
| 115 适配器：`ShareFiles` / `SaveShare`（share/receive） / `UploadFile`（极简上传 ≤5GiB） / `Delete` | ✅ 真实实现（M-2 已实测回填；`ShareFiles`/`SaveShare` 于 2026-12-30 用自建分享真机闭环） | 同上 + `internal/netdisk/p115_share.go`、`p115_upload.go` |
| 115 适配器：`Mkdir`（`EnsureDir` 幂等建含父目录）+ `UploadFileMultipart`（4.0 分片/秒传，>5GiB） | ✅ 真实实现（2026-12-29 已真机验证；目录型跨盘依赖） | `internal/transfer/p115_adapter.go`、`internal/netdisk/p115_upload4.go` |
| 目录型跨盘（空目录子任务：`ShareFile.IsDir` → `Mkdir`，`FilePath` 尾斜杠标记，不下载/不查重） | ✅（2026-12-31，单测 `TestCrossPanEmptyDirSubtask`） | `internal/transfer/adapters.go`、`quark_adapter.go: walkShare`、`service.go: runCrossPan` |
| 夸克适配器：转存 / 直链 / 删除 | ✅ 真实实现（M-3 已实测回填） | `internal/transfer/quark_adapter.go` |
| 配置项 `transfer.*`（退避/重试/写间隔/只读间隔/只读并发/分片/中转目录/轮询/夜间窗口 `night_window` + `night_window_tz`）与 `netdisk.p115_organize_cid`（115 待整理目录 cid，云离线 `wp_path_id` 单一事实源，默认 `"0"`） | ✅ | `internal/config/config.go`、`deploy/config.example.yaml`、`internal/transfer/config.go` |
| serve 常驻 worker 接线 | ✅ | `cmd/pandanexus/serve.go`、`internal/server/web.go: prepareWeb` |
| 页面：转存任务（类型选择、尝试次数、耗时、子任务进度/原因） | ✅ | `internal/server/web.go` |
| 页面：夸克 Cookie 绑定/解绑/状态 | ✅ | `internal/server/netdisk.go`（`POST /netdisk/quark/cookie`、`/netdisk/quark/unbind`） |
| 单测（幂等键归一、查重 skipped、未实测降级、风控冷却持久化与升级、只读退避重试、写失败需人工、断点续传、风控信号分类、任务隔离中转子目录、空目录子任务） | ✅ 20+ 项 | `internal/transfer/service_test.go`、`internal/transfer/adapters_test.go` |
| 探针：`probe p115 --rate [--rate-burst]`（限速实测 / V-6 高频试探）、`--write-share`（分享转存实测）、`probe quark --e2e`（独立 `probe-<ts>` 子目录） | ✅（2026-12-30/31 真机跑通） | `cmd/pandanexus/probe_p115_rate.go`、`probe_p115.go`、`probe_quark.go` |
| 离线能力验证（`pandanexus verify` BR-2 相关，全量 105 项 PASS） | ✅ | `cmd/pandanexus/verify.go` |

### M-3 实测结论（2026-12-28，夸克真机，Cookie 绑定后）

| 接口 | 端点 / 形态 | 实测结果 |
|---|---|---|
| 分享令牌 | `POST /share/sharepage/token` `{pwd_id, passcode}` → `stoken` | ✅ 返回 44 字符 stoken |
| 分享详情 | `GET /share/sharepage/detail`（`drive-h` 域，`pwd_id+stoken+pdir_fid`） | ✅ 返回 `fid`/`share_fid_token`/`file_name`/`size`/`dir`；可递归翻子目录（目录分享根层 1 个目录 → 展开 28 个文件） |
| 转存 | `POST /share/sharepage/save`（`fids`+`fids_token`）→ 异步 `task_id` | ✅ 轮询 `status=2` 完成；根层项整体转存即保留目录结构 |
| 取直链 | `POST /file/download`（`fids`） | ✅ 返回 `dl-pc-sz.drive.quark.cn` 直链（约 6 小时有效）；**必须带 PC 客户端 UA**（否则 23018） |
| 下载 | 直链 + `Range` | ⚠️ **CDN 必须带 Cookie**（同一 URL 带 Cookie → `206` + 正确 `Content-Range`；不带 Cookie → `412 Precondition Failed`，Tengine 262B 错页）。故 `Downloader` 增加 headers 参数，`Quark.DownloadURL` 返回 `DownloadLink{URL, Headers}` |
| 删除 | `POST /file/delete` `{action_type:2, filelist:[fid], exclude_fids:[]}` → 异步 `task_id` | ✅ 轮询 `status=2`；已实测删除整个中转目录 |

- 适配器级端到端：`probe quark --share <url> --e2e` 跑通「转存 → 展开 28 文件 → 取链 → 带 Cookie 下载 1024 字节（`MZP` 头，PE 文件）→ 清理中转目录」。
- 影响：夸克 CDN 强制 Cookie，若服务端网络被夸克判为异常出口仍可能 412（IP/ASN 级封锁已有公开案例），届时需换出口或降级。
### M-2 实测结论（2026-12-28，115 真机，xibei16g，只读 + 串行写探针）

| 能力 | 端点 / 形态 | 实测结果 |
|---|---|---|
| 列目录 / 查大小 | `GET webapi.115.com/files?aid=1&cid=…&show_dir=1&limit=1150` | ✅ 既有（`p115_files.go`） |
| 建目录 | `POST webapi.115.com/files/add`（`pid` + `cname`）→ `cid` | ✅ `EnsureDir`（`p115_share.go`） |
| 分享创建（share send） | `POST webapi.115.com/share/send`（form：`file_ids`+`is_asc`+`order`+`ignore_warn`；带 Cookie/`Referer: https://115.com/`/`X-Requested-With`/`Origin`） | ✅ 真机实测（2026-12-30）：返回 `share_code`/`receive_code`/`share_url`/`share_command`/`share_title`/`file_count`/`folder_count`/`total_size`；默认 15 天 |
| 取消分享 | `POST webapi.115.com/share/updateshare`（form：`share_code`+`action=cancel`） | ✅ 真机实测（2026-12-30）：`{state:true,errno:0}`；取消后 `share/snap` 的 `share_state` 变 `4` |
| 取分享清单 | `GET webapi.115.com/share/snap`（`share_code`+`receive_code`+`cid`/`offset`/`limit`+`last_password`） | ✅ `ShareListAll` 逐 cid 翻页，返回 `fid/cid/n/s/pc`（目录取 `cid`、文件取 `fid`）；2026-12-30 真机发现条目 `cid` 可为数字 `0`，已修（`flexString`） |
| 转存（share receive） | `POST webapi.115.com/share/receive`（form：`share_code`+`receive_code`+`file_id`+`cid`+`last_password`） | ✅ 已落代码并经跨盘真机链路间接验证；2026-12-30 用自建分享 `--write-share` 真机转存「目录+文件」2 项并通过 |
| 删除（含目录） | `POST webapi.115.com/rb/delete`（form `pid`+`fid[i]`） | ✅ `DeleteFiles`（幂等；回收站） |
| 上传（极简路径） | `GET …/uploadinfo`（ECS/DP）→ `POST iv-cdn…sampleinitupload`（`checkpolicy=1/1/1`、`cid`、`filename`、`fileid=sha1`）→ `POST oss-cn-shenzhen…`（multipart POST，`key`/`OSSAccessKeyId`/`policy`/`signature`/`callback`/`file`）→ 回调登记 | ✅ 4MB 文件真机上传成功（3.29s，`file_id`/`pick_code` 回填，核对大小一致，删除探针目录） |

- 上传约束（实测）：`policy` 的 `content-length-range` 上限 = **5 GiB**；响应字段 `file_size` 为字符串（已做宽容解析）；`fileid`/`pick_code` 缺一即视为失败。
- 结论 D-8：115 极简上传是「整文件单请求」，无法按片续传 → `P115` 契约由 `UploadPart` 改为 `UploadFile(ctx, targetPath, size, io.Reader)`，服务层用 `io.Pipe` 把夸克分片下载与上传串起来（不整文件入内存）；>5GiB 返回明确错误（115 4.0 分片/秒传路径留待后续迭代）。
- 跨盘全链路真机首次跑通（2026-12-28，xibei16g，`pandanexus transfer --kind crosspan`）：
  - 输入：夸克分享 `水杉输入法`（28 个文件，约 1.7GB）→ 115 `/pandanexus-probe-e2e`；28/28 子任务 `done`（下载→上传→校验大小全部通过），耗时 6m13s（≈4.7MB/s），中途重试第 1 次因 15 分钟 ctx 超时中断。
  - 失败恢复：中断后由 serve worker 自动重试（attempts=2），**复用已有子任务**（不重复向夸克中转目录转存，避免 `水杉输入法(1)` 重复副本），已 `done` 的子任务跳过，从断点继续；终态落库改用独立 ctx（超时也不会卡在 resolving/transferring），并加 `recoverStale` 复位 15 分钟无进度的执行中任务。
  - 顺带修复：夸克中转目录绝对路径被重复拼接（`/pandanexus-transfer/pandanexus-transfer` → 清理失败，已修 + 单测）；115 目标目录不存在时视为空并由上传自动建目录。
  - 清理：115 目标目录经 `probe p115 --rm` 删除；夸克 `/pandanexus-transfer` 经 `probe quark --delete` 清空；中转目录清理已恢复成功。
  - 观测：worker 日志含任务/文件级开始与结束（`transfer: 任务 N 开始 …` / `transfer: 文件开始 …` / `transfer: 任务 N 结束 state=… elapsed=…`）；`pandanexus transfer --url --dir --kind [--run=false]` 可不经登录态跑转存任务。
- ~~仍待办：>5GiB 单文件（115 4.0 分片/秒传路径）~~ → 2026-12-29 已实现并真机验证（10MiB / 700MiB / 6GiB 闭环通过，见附录）。
- ~~仍待办：限速/风控数值（V-4/V-6）压测~~ → 2026-12-29 已实测（`probe p115 --rate`，见下「M-4 限速实测」）；~~V-6 高频试探~~ → 2026-12-31 `--rate-burst` 实测（至只读 16 req/s、写 100ms 间隔）未触发任何风控响应。
- ~~仍待办：中转目录清理为「删整个 `/pandanexus-transfer`」~~ → 2026-12-29 已改为**每任务独立中转子目录** `<QuarkTempDir>/task-<taskID>`：`SaveShare` 转存到该子目录、`DownloadURL` 拼 `task-<id>/` 前缀取链、批次成功只 `Delete` 自己的子目录（`service.go` 的 `taskTempRel` / `runCrossPan` / `transferFile`）；`probe quark --e2e` 改用 `probe-<ts>` 子目录，不再误删中转根目录。

### M-2 收尾：115 分享创建 / share snap 真机实测（2026-12-30，xibei16g）

> 探针：`probe p115 --share-live`（建探针目录/上传 2 个小文件/创建分享）、`--share-snap <链接>`（只读）、`--share-cancel <share_code>`；测试产物均为探针自建，不触碰用户真实文件。

| 能力 | 请求 / 响应关键字段（实测） | 结果 |
|---|---|---|
| 分享创建 | `POST https://webapi.115.com/share/send`，form `file_ids=<fid>,<cid>&is_asc=1&order=file_name&ignore_warn=1` → `data`: `share_code="swli5sf365v"`、`receive_code="bdb7"`、`share_url="https://115cdn.com/s/swli5sf365v"`、`share_command="/swli5sf365v-bdb7/"`、`share_title="sub等2个文件(夹)"`、`file_count=1`、`folder_count=1`、`total_size=3072`、`share_ex_duration="15天"`、`share_ex_time=1799890411`（创建时间 1798594411，即默认 15 天） | ✅ `state:true, errno:0` |
| 取分享清单（根层） | `GET /share/snap?share_code=…&receive_code=…&cid=0&offset=0&limit=110&format=json` → `data.count=2`、`data.list[]` 含目录 `n=sub,cid="3595…",pid="0",fc=0,s=1024` 与文件 `n=probe-a.bin,fid="3595…",cid=0,fc=1,s=2048`；`data.shareinfo{share_title,share_state=1,receive_code,expire_time,file_size=3072,snap_id,receive_count}`、`data.share_state=1` | ✅ 2/2 项解析正确（修 bug 后） |
| 取分享清单（子目录） | `cid=<sub_cid>` → `data.list[]` 1 项 `n=probe-b.bin,fid="3595…",s=1024` | ✅ 文件 `ParentCID` 正确回填子目录 cid |
| 分享转存（复用自建分享） | `probe p115 --write-share`：解析根层 2 项 → 逐项 `share/receive` 转存到探针目录 → 列目录核对（目录 `sub` size=0 + 文件 `probe-a.bin` size=2048）→ 删探针目录 | ✅ 2 项均转存成功，随后清理干净 |
| 取消分享 | `POST /share/updateshare`（`share_code`+`action=cancel`）→ `{state:true,errno:0,error:""}` | ✅ 取消后 `share/snap` 的 `share_state` 由 `1` 变 `4`（`receive_count=2`） |
| 限速表现 | 全程串行、约 20 次请求（2 次小文件上传 + share/send + 3 次 snap + 2 次 receive + 删除/取消等），单次请求耗时约 60–400ms（清理删目录约 2.2s）；未做任何高速率试探 | ✅ 无限流/风控信号 |

- **发现的代码 bug（已修 + 单测）**：`internal/netdisk/p115_share.go` 的 `ShareSnap` 条目结构把 `fid/cid/pid` 声明为 `string`，但真机 `share/snap` 根层**文件项的 `cid` 是 JSON 数字 `0`**（目录项 `cid` 才是字符串）→ `json.Unmarshal` 整条失败后被 `continue` 静默跳过：实测修复前根层 2 项只解析出 `sub` 1 项（根下文件丢失，`--write-share` 也会漏转存）。修复：新增 `flexString` 宽容解析字符串/数字用于 `fid/cid/pid/pc`；`fc` 仅在字段确实存在且为 0 时才判目录；补单测 `TestShareSnapNumericFields`（fake httptest，数字 `cid:0` 文件项 + 字符串 cid 目录项）。
- **与代码实现的差异 / 注意点**：`ShareSnap` 只返回条目列表，不校验 `data.share_state`；实测已取消分享（`share_state=4`）对**分享者本人**调用 `share/snap` 仍返回 `state:true,errno:0` 且列出条目（`ShareReceive` 才会失败）。消费方若需判断分享有效性，应额外检查 `share_state==1`（当前转存流程依赖后续 `share/receive` 报错，不阻塞）。
- 响应里 `share_url` 域名为 `115cdn.com`（非 `115.com`），`ParseP115Share` 已兼容两者。
- 清理：测试分享已 `--share-cancel`，探针目录 `/pandanexus-probe-share-20261230-013329` 与 `--write-share` 的 `/pandanexus-probe-20261230-013711` 均已删除，根目录确认无 `pandanexus-probe` 残留。

### M-4 / V-4 / V-6 限速实测（2026-12-29，xibei16g，`probe p115 --rate`）

实测结果（真实 115 账号，总量 ≈ 41 次请求）：

| 档位 | 请求数 | 结果 | 延迟 |
|---|---|---|---|
| 只读 1 req/s（gap 1000ms） | 15 | 15/15 ok | min 46ms / avg 72ms / max 264ms |
| 只读 2 req/s（gap 500ms） | 10 | 10/10 ok | avg 70ms |
| 只读 4 req/s（gap 250ms） | 6 | 6/6 ok | avg 58ms |
| 写 3s 间隔（建目录/删目录交替） | 5 | 5/5 ok | avg 169ms |
| 写 1s 间隔（建目录/删目录交替） | 5 | 5/5 ok | avg 141ms |

- **未触发任何限流/风控信号**（无 429/403/405/418、无 590075/770004、无「操作过快」类业务错误）。
- **V-6 真机高频试探（2026-12-31，`probe p115 --rate --rate-burst`，已获用户同意）**：追加档位——只读 8 req/s（8 次）、只读 16 req/s（16 次）、只读零间隔连发 ×20、写 300ms 间隔（6 次）、写 100ms 间隔（6 次）——**全部成功（fail=0），115 依旧无限流/风控响应**（写 100ms 档单次最慢 2.19s 为服务端抖动）。结论：115 业务接口对 ≥16 req/s 只读与 100ms 写间隔不敏感；当前保守默认值（只读 1000ms、写 3000ms）有 **≥16 倍 / 10 倍**余量。`V-6` 的「真实风控响应识别」仍只有 `ClassifyError` 单测覆盖（对 429/403/405/418/590075/770004），**不再向更高频试探**（继续加压有账号需人工验证风险，收益低）。
- **回填默认值（保留 2~3 倍余量，未改动）**：`transfer.min_read_gap_ms=1000`、`min_write_gap_ms=3000`、`read_concurrency=1`、`backoff_sec=[60,120,240,480]`、`max_attempts=4`；4.0 分片 `8MiB`（实测 2/88/768 片均通过，8192 片上限下支持到 64GiB）；`part_size_mb=4`（仅用于下载分片/进度）。
- 社区口径（交叉验证）：业务接口 1 req/s（上限 2）、单账号同时在途 1、日预算 8000~10000 次；`429` 冷却 60s→5m→15m→30m；`590075/770004` 停批 ≥45 分钟；`405/418` 风控页；`990020` 上传被封。
- 复现：`pandanexus probe p115 --config config.yaml --rate`（任一次出现限流/风控信号立即中止后续档位并冷却 60s 后返回）。

### 状态：已完结（2026-12-31）

BR-2.1–BR-2.9 全部落地并真机验证（M-2/M-3/M-4/V-4/V-6 已实测回填，真分享链转存、跨盘全链路、4.0 分片上传、夜间窗口均已上线）。无遗留待办；「到窗口结束硬停（每文件检查窗口）」经用户确认不做。以下为历史待办，均已关闭：

### 仍未完成（阻塞在实测/用户侧）

- ~~**M-2 剩余**：115 分享详情 / 转存（share receive）接口、上传端点、删除接口~~ → 2026-12-28 已实测回填并跨盘真机跑通；~~分享创建 / share snap 收尾~~ → 2026-12-30 已实测回填（含 `cid:0` 数字字段解析修复）。
- ~~**M-3**：夸克转存 / 下载直链（含有效期）/ 删除接口~~ → 2026-12-28 已实测回填（`quark_adapter.go`）。
- ~~**M-4 / V-4**：限速数值（写间隔、退避序列、分片大小、只读并发）~~ → 2026-12-29 已实测（保守默认值保留余量）。~~**V-6**~~ → 2026-12-31 已做高频试探（至只读 16 req/s、写 100ms 间隔）未触发任何风控响应；分类规则单测覆盖 429/403/405/418/590075/770004。
- ~~**可选**：目录型跨盘~~ → 2026-12-31 已实现：`ShareFile.IsDir` + `P115.Mkdir`；夸克 `walkShare` 空目录发独立目录项；服务层目录子任务 `FilePath` 带尾斜杠（如 `特典/花絮/`），只 `EnsureDir` 不下载/查重，`state=done, reason=空目录`（单测 `TestCrossPanEmptyDirSubtask`）。转存链路不需要（整体转存根层项保留结构）。
- ~~**可选**：夜间窗口~~ → 2026-12-31 已实现（`transfer.night_window`，窗口外不启动新任务，到点自动开始；见 §6）。

### 附录：115 分片 / 秒传（4.0 路径）真机验证（2026-12-29，xibei16g）

> 协议细节见下节调研结论；实现：`internal/netdisk/p115_upload4.go`（`UploadFileMultipart`），适配器：`internal/transfer/p115_adapter.go: UploadFileMultipart`，探针：`probe p115 --upload4 <bytes>`。真机跑通：10MiB（2 片 7.1s）、700MiB（88 片 6m56s）、6GiB（768 片 1h1m，≈1.9MiB/s）均「上传→列表核对大小→删探针」闭环通过；跨盘服务层 `transferFile` 已按文件大小自动分流（≤5GiB 极简路，>5GiB 落盘暂存 + 4.0 分片）。

踩坑记录：

- Cookie `UID` 带后缀（如 `594267360_R2_1798368389`），而 `uploadinfo` 的 `user_id` 与 4.0 `sig/token` 用的是纯数字 UID → `normalizeP115UID` 取 `_` 前段（极简路 sampleinitupload 接受带后缀原值，无需处理）。
- `initupload` 表单 `token` 必须含 4.0 协议的 `appversion=36.2.28`；响应为明文 JSON 或 AES+LZ4 压缩流，两种都要解。
- OSS STS 有效期 ≈ 1h，长上传需在片间检查过期并刷新（已实现 `validFor(1m)` + 失败重试内刷新）。
- 合并响应丢失时用 `files/search?search_value=<sha1>` 兑底确认（已实现 `confirmUploadedBySHA1`）。
- `probe` 的 60s 全局 ctx 不够大文件用（`--upload4` 已改独立无超时 ctx）；6GiB 随机临时文件不能落 `/tmp`（tmpfs 只有 7.9G），改落 `/opt/pandanexus/tmp/`。

- 115 **没有**自己的分片/合并接口；分片全在 **阿里云 OSS（`oss-cn-shenzhen`）**，115 只有 `initupload`（秒传判定）、`gettoken`（STS）、OSS 回调登记三件事。
- 三段式流程（替换当前 >5GiB 报错留待后续）：
  1. `POST https://uplb.115.com/4.0/initupload.php?k_ec=<ticket>`：body 为 **AES-128-CBC 加密**的表单（`appid=0, appversion=36.2.28, userid=UID, filename, filesize, fileid=整文件SHA1大写, preid=前128KB SHA1, target=U_1_<cid>, sig, token, t`），响应首字节 `{` 明文 JSON，否则 AES 解密 + LZ4 分块。`status`: 2=秒传命中（直接完成）/ 1=需上传（给 bucket/object/callback/callback_var）/ 7=区间 SHA-1 挑战（`sign_check="start-end"` 填 `sign_val`+`sign_key` 重发）。
     - `sig = UPPER(SHA1(userkey + LOWER(HEX(SHA1(userid+fileid+target+"0"))) + "000000"))`
     - `token = LOWER(HEX(MD5("Qclm8MGWUv59TnrR0XPg"+fileid+filesize+sign_key+sign_val+userid+t+LOWER(HEX(MD5(userid)))+appversion)))`
     - `userid/userkey` 来自 `POST https://proapi.115.com/app/uploadinfo`（或 `GET webapi.115.com/files/uploadinfo`），`userid`=Cookie `UID`。
     - 参考 Go 可搬：115driver `pkg/driver/upload.go`；Rust `driver115` `src/driver/upload.rs`（sig/token/k_ec/AES/CRC32/LZ4/回调齐全）。
  2. `GET https://uplb.115.com/3.0/gettoken.php`（Cookie）→ STS（约 1h 有效，50min 刷新）。
  3. OSS：`POST https://{bucket}.oss-cn-shenzhen.aliyuncs.com/{object}?uploads&sequential&x-oss-enable-sha1` → **串行** `PUT ?partNumber=N&uploadId=…`（N 从 1；OSS 硬下限 100KB，建议 ≥8MiB；`sequential` 必须串行、乱序被拒；每片 `ETag==MD5(片)`；可带 `Content-MD5`）→ `POST ?uploadId=…` Complete（`x-oss-callback`/`x-oss-callback-var` base64，响应体即 115 登记 JSON，判定 `state==true && data.file_id!="" && data.pick_code!="" && data.sha1==本地SHA1 && data.file_size==filesize && "U_1_"+data.cid==target`）。**必须开 `x-oss-enable-sha1`**，否则回调缺 `${sha1}` 登记失败。
- 秒传：`status=2` 即完成，`pickcode` 为最终文件码（与 `status=1` 的票据 pickcode 不同）。合并响应丢失时用 `GET webapi.115.com/files/search?search_value=<sha1>&cid=<cid>` 兜底确认；`DELETE ?uploadId` 可 Abort。
- 续传：OSS `ListParts`（`?uploadId=…&part-number-marker=n`）；115 `resumeupload.php` 仅取回上传目标，**不能**当完成通知。
- 风控口径：业务接口 1 req/s（上限 2）、单账号同时在途 1、日预算 8000~10000 次；OSS PUT 单独队列、串行；`429` 冷却 60s→5m→15m→30m，`590075/770004` 停批 ≥45 分钟，`405/418` 风控页；`990020` 上传被封停该账号上传。
- 目前线上走的是 ≤5GiB 极简路（`sampleinitupload.php` 明文表单 + 单请求 multipart）；>5GiB 单文件需实现上面的 4.0 三段式（约 6 个端点 + AES/LZ4/k_ec 编解码），并可顺带走秒传。
