# 全功能离线验证（`pandanexus verify`）

| 项 | 内容 |
|---|---|
| 日期 | 2026-12-27 |
| 命令 | `pandanexus verify [--db FILE] [--root DIR] [--force]` |
| 代码 | `cmd/pandanexus/verify.go` |
| 运行环境 | xibei16g（Debian 13，`/opt/pandanexus/bin/pandanexus`，`0.0.1-dev`） |
| 结果 | **223 项断言全部通过（PASS=223 FAIL=0，2027-01-02：BR-7 V-5e 探针超时默认回调 8s + 连续失败阈值 `fail_alert_threshold`=2 新增 2 条断言（巡检连续 2 次失败才告警、交叉验证首次失败不告警）；此前 221 项（2026-12-31：BR-12 实现落地新增 11 条断言（回滚预案旧环境零写、进度指纹摘要稳定与保留率 100%、保留率下降列出差异字段、Emby 配置目录摘要稳定排除 cache、路径对齐/缺失/媒体根不一致/rel 越界、Emby 容器库路径经 media_mount 映回宿主根口径一致、规则导出幂等导入、规则文件原子写回读、迁移运行记录回读、任意敏感键脱敏）→ BR-12 共 14 条（含原 3 条基础断言）；此前 210 项：BR-11 补全新增 19 条断言（BR-7 巡检落报告/轮次 ID 唯一、按日与按服务回看 API 匿名 401 与登录后、导出按服务过滤并核对 probe_record、/reports 页回看、真实采集快照脱敏不含凭据、快照 API 匿名 401 与登录后创建/列表、diff、/snapshots 页、留存配置默认值/映射/过期清理同步删文件与 DB 行/retention_policy/总量上限）→ BR-11 共 28 条；此前 191 项：BR-10 代码收尾新增 9 条断言 → BR-10 共 19 条（gateway 入口地址取 `gateway.addr`、Emby/SSH 可见性、gateway 为空回退、指数退避锁定与到期放行、不可信/可信 XFF、暴露面自动探活成功/失败/无信号、暴露面 GET 与人工 POST）；此前 182 项含 BR-9 采集接线 + 展示层/API 合并（12 条断言）与 BR-9 配额适配器/quota_probe 门控；174 项含 BR-7 V-5b 2 条、172 项含 BR-8 3 条、169 项含 BR-7 增补 11 条、158 项含 BR-4 语言回退附加图片、157 项含 BR-07 巡检器/退避/no_signal/应用单元 API 与 /health 页面、146 项含 BR-6 与 BR-5 W-13）**，本地执行通过 |

## 1. 这个命令做什么

用**真实的 internal 包 + 真实的 SQLite/文件系统**，把 BR-1–BR-12 的十二条能力各跑一遍完整主链，只把**外部依赖**（115 / 夸克 / TMDB / Emby / PanSou 来源 / CDN / 通知通道）换成本地假适配器。

不联网、不写生产库：默认在临时目录新建 SQLite 与媒体根，跑完自动清理。

```bash
# 服务器上
/opt/pandanexus/bin/pandanexus verify

# 指定库与媒体根
pandanexus verify --db /tmp/v.db --root /tmp/v-media
```

退出码：全部通过 0，有失败非 0 并列出失败断言。

**防误用护栏（2026-12-30 事故后加）**：不传 `--force` 时，若 `--db` 指向的既有文件非空，或 `--root` 指向的非空目录，命令直接拒绝执行（err 退出），避免把假条目/假凭据写进生产库或把假媒体目录写进生产媒体根。默认（不传 `--db/--root`）走临时目录不受影响；确需在已有数据上跑需显式加 `--force`。

## 2. 覆盖的断言（按 BR 分组）

| BR | 验证点（每项都是 [PASS]/[FAIL] 一行） |
|---|---|
| BR-1 资源发现 | 三来源分组返回（可用 / 失败 / 停用）；标题画质与网盘类型归一化；失败标 failed、停用标 skipped；已在库标记 in_library；来源状态 degraded → 连续 3 次 failed 并设退避；同关键词二次检索命中缓存；GitHub atom 上游变更解析为提示（added/removed）；提示幂等写入；非法分享链接被拒；跨来源同分享码互标 also_in_sources、独家条目不标；采纳闭环：首次设置+登录 → 上游同步写入提示（API）→ 提示清单含新插件 → 采纳单条（adopted=1）→ 重复采纳幂等（skipped=1）→ 采纳后来源进入来源清单并参与检索（假站点条目）；检索页 SSR 提示「可输入中文片名或外文原名」；检索历史超期清理（90 天 cutoff）与保留期内保留 |
| BR-2 转存与跨盘 | 密钥文件生成；Cookie AES 加密落库并可还原、库中无明文；提交转存任务；重复提交幂等；分享转存执行到 done；跨盘分片上传 + 校验 done；批次完成后清理夸克中转目录；目标已存在同名项标 skipped 不重复转存；未实测接口落 failed 且写「适配器接口待实测」；429 风控落 rate_limited 且标记凭据状态；403 落 auth_invalid |
| BR-3 整理与分类 | 电影按规则命名归类（`电影/欧美/星际穿越 (2014)/… - 1080p.mkv`）；剧集按季/集（`Season 01/… S01E03`）；未识别进未识别目录并落库 unmatched_item=1；文件实际移动到目标位；同源重复整理幂等 skipped；分类规则对照能识别未声明目录 |
| BR-4 元数据刮削 | 刮削写本地 NFO 与海报/背景图；NFO 含标题年份；zh-CN 缺字段回退 en-US；字段级锁定优先；出网不可达挂起且只告警一次、不写任何文件；恢复后队列自动续跑 |
| BR-5 入库与续期 | 入库写 `.strm` 并落 strm_link；入库任务幂等键不重复建行；续期窗口内 URL 不变 → unchanged；URL 变化 → 原子覆盖并记 renewed_at；403 → 降级且保留 `.strm`；状态机禁止跨级跳转 |
| BR-6 客户端接入 | 推荐地址 = 入口 + `/emby`；二维码数据 = 推荐地址；配置片段含推荐/局域网/家外三个地址、`Emby`、`/emby`、认证与自动发现提示；客户端矩阵覆盖手机/PC/电视等 ≥3 类；`/emby/*` 路径校验通过、非 Emby 路径被拒；Build 用互不相同的 entry/lan/wan/native 参数，局域网与家外地址分别按各自基地址拼接 `/emby`、原生 Emby 地址保留；认证说明覆盖 Emby 自认证 / 公网 `Users/Public` 空列表需手输 / 中枢页面走中枢会话；差异说明写明 `:8096` 不推荐与 `:18096` 废弃；地址硬要求覆盖 `/emby` 只带一层、禁止 `:8096`/`:18096`、漏 `/emby` 症状（中枢登录页）、自动发现失效需手填、`System/Info/Public` 核对；SenPlayer 步骤含「不要选 Jellyfin」与「主机 / 端口 / 路径」分栏；通用步骤含家外地址 / 直连 115 / 不转码；PC 步骤含手填地址；自测清单 ≥4 条且含 `System/Info/Public` 与 `/emby/Sessions`；`config.Server` 的 `lan_base_url`/`wan_base_url` 空回退 `EntryBaseURL`、显式值去尾斜杠；真实 `/onboard` 页面渲染 200 且含推荐/LAN/家外地址、二维码 `data:image/png;base64`、认证说明、自测清单关键词 |
| BR-7 健康巡检 | 探测执行并落 probe_record；同故障 open 期间去重不重复推；告警推送通知通道；恢复推送恢复通知；通知首次失败重试成功；内外网探测结果冲突可识别；巡检器 `ProbeLoop` 按 kind 调度并执行全部探测项；探测失败落告警且 `no_signal` 不告警；`FirstFailureSince` 跳过 `no_signal` 记录；`GET /api/v1/health/units` 返回存活/功能/深探测三类应用单元；`/health` 页展示应用单元（端口/最近探测/异常原因/无信号标记）；BR-7.5 跨盘失败计数与待整理首见时间 SQLite 持久化（重开库读回、清零/清理）；115 探测异常分支离线断言（缺凭据标 `no_signal` 且不告警；凭据失效标 `failed` 并落 warning 告警；恢复有效标 `ok` 并解除告警）；115 / 夸克链路内外矛盾交叉验证（内部凭据/冷却/限流告警 × 外部探测快照判定，矛盾告警、一致解除、无信号不告警）；probe_record 保留期清理（`health.record_retention_days` 默认 30 天 cutoff 下超期旧记录删除、保留期内新记录保留） |
| BR-8 不变量守护 | 四项不变量执行、正常配置全 ok、取值来源留证写入 invariant_check；真实 Inspector 读取 Emby 字段并判破坏、入口一致性 ok、留证带接口与字段路径；运行期会话 `TranscodingInfo` 判 INV-2 violated 并留证字段取值（IP 不落库）；静态开关关闭但运行期转码仍判 violated；会话空闲判 ok 且 `Sessions` 读数留证 `none`；刮削开关被打开判 violated 并触发 critical 告警；读不到取值判 no_signal 不判 ok；一次性初始化写入留审计 |
| BR-9 容量 | 全部断言跑在独立临时库/临时媒体根（不写生产库）；快照采集成功；覆盖 115 / 夸克 / 宿主盘 / 索引体积四目标；配额查询按 TTL 缓存不重复调用（first=1 afterSecond=1）；宿主盘超阈值触发 warning / 恢复 resolve / 超 critical 阈值触发 critical 告警（阈值可配，80/90 默认由 `internal/capacity` 单测覆盖）；`/api/v1/capacity` 匿名 401；`/capacity` 匿名 303 → `/login`；`/api/v1/capacity` 登录后返回四目标与人类可读字段（`used_percent`/`*_human`/`source`/`captured_at`）；`/capacity` 登录后 200 且渲染四目标与「无信号源」（no_signal 不显示 0） |
| BR-10 统一入口与认证 | 创建单账号并检出；正确口令登录签发会话、会话校验通过；错误口令拒绝；连续失败触发临时锁定并指数退避（锁定档位随失败数升级、到期放行）；登出后会话失效；暴露面清单落库且含入口与 Emby 协议路径；入口地址优先取 `gateway.addr` 且为空时回退 `server.addr`；Emby 原生不可见、SSH 固定不公网可见；不可信直连伪造 XFF 被忽略、可信代理 XFF 被采信；暴露面自动探活（成功/失败/无信号）入 BR-7 探针；`/api/v1/exposures` GET（清单+最近探活）与 POST（按 service 幂等 upsert，需登录）；登录成败均留日志；共 19 条断言 |
| BR-11 报告留存 | raw gzip 按日分档写盘 + derived 摘要；按日回看原始记录含原始值；按服务过滤回看；导出 json 与 markdown 健康摘要（按服务过滤、rounds/no_signal/耗时统计、probe_record 核对一致）；报告主记录落库；BR-7 周期巡检每轮落报告且轮次 ID 唯一；`/api/v1/reports/day` 与 `/api/v1/reports/export` 匿名 401 / 登录后可用；`/reports` 页按日按服务回看；配置快照脱敏凭据；快照 SHA 落库；快照差异可对比；真实采集快照脱敏不含凭据（中枢/Emby/暴露面/分类/代理摘要）；快照 API 匿名 401 / 登录后创建与列表 / diff / `/snapshots` 页；留存配置默认值（raw 7d/摘要 90d/200MB）与校验、时长映射；过期清理删文件并同步删 report/report_artifact 行；retention_policy 落库；总量上限删最旧档并同步删 DB 行；共 28 条断言 |
| BR-12 迁移与回滚 | 迁移前配置快照可保存并回档读取（SHA 一致）；同快照自比无差异（回滚校验）；迁移快照不含凭据明文；回滚预案含停机/还原/切回/只读校验步骤且旧环境零写；进度指纹摘要稳定排序且迁移前后一致保留率 100%（BR-A10）；进度/收藏变化时保留率下降并列出差异字段；Emby 配置目录摘要稳定且默认排除 cache；路径对齐 .strm 无失配、缺失文件记 strm_missing（BR-A11）；媒体根不一致与 rel 越界均记失配；Emby 容器库路径经 media_mount 映回宿主根后库路径口径一致（BR-A11）；分类规则可导出且幂等导入；分类规则文件原子写入并可回读；迁移运行记录与校验明细可落库回读；快照脱敏对任意敏感键均生效；共 14 条断言 |

## 3. 这次跑出来顺带修的两个缺陷

1. **搜索聚合器没调用 `Normalize`**：来源 `Fetch` 返回的条目原样进结果，`PanType / Quality / IsQuark / Source` 全空。已在 `internal/search/search.go` 的 `runFetch` 里补上 `Normalize(name, items)`。
2. **`onboard.Build` 的 WAN 地址**：早前把 WAN 地址也拼成了入口地址（`RecommendedBaseURL`），属于复制粘贴错误，已改为传入的 `wanBase`。

## 4. 这个命令验不了什么（外部依赖仍需真凭据）

`verify` 用假适配器，**证明的是中枢自身逻辑（状态机、幂等、落库、文件写入、降级/挂起/续期分支）正确**。下面这些必须等真凭据 / 真环境才能实测（对应 `docs/todo.md` 的 M 与 V 项）：

- 115 / 夸克 真实接口与风控边界（M-2 / M-3 / M-4 / V-4 / V-6）
- TMDB 真 Key 与经代理出网（U-1、BR-4.3）
- Emby 真实 API（M-8：API Key、会话字段、库刷新、ServerId）
- 盒子侧 V-1（客户端起播、Range、302 Location）与 M-6（115 直链是否过期）
- ~~PanSou 实际启用来源基线（M-1）~~（2026-12-28 已取消；改为公开源清单 + 实测可达，见 `docs/tech/br-01-resource-discovery.md`「来源实测」）
