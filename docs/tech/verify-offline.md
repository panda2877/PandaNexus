# 全功能离线验证（`pandanexus verify`）

| 项 | 内容 |
|---|---|
| 日期 | 2026-12-27 |
| 命令 | `pandanexus verify [--db FILE] [--root DIR]` |
| 代码 | `cmd/pandanexus/verify.go` |
| 运行环境 | xibei16g（Debian 13，`/opt/pandanexus/bin/pandanexus`，`0.0.1-dev`） |
| 结果 | **124 项断言全部通过（PASS=124 FAIL=0，2026-12-30：BR-4 出网自愈 + BR-7 出网管理与通知通道 + BR-8 真实 Inspector）**，本地与服务器一致 |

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

## 2. 覆盖的断言（按 BR 分组）

| BR | 验证点（每项都是 [PASS]/[FAIL] 一行） |
|---|---|
| BR-1 资源发现 | 三来源分组返回（可用 / 失败 / 停用）；标题画质与网盘类型归一化；失败标 failed、停用标 skipped；已在库标记 in_library；来源状态 degraded → 连续 3 次 failed 并设退避；同关键词二次检索命中缓存；GitHub atom 上游变更解析为提示（added/removed）；提示幂等写入；非法分享链接被拒；跨来源同分享码互标 also_in_sources、独家条目不标；采纳闭环：首次设置+登录 → 上游同步写入提示（API）→ 提示清单含新插件 → 采纳单条（adopted=1）→ 重复采纳幂等（skipped=1）→ 采纳后来源进入来源清单并参与检索（假站点条目）；检索页 SSR 提示「可输入中文片名或外文原名」；检索历史超期清理（90 天 cutoff）与保留期内保留 |
| BR-2 转存与跨盘 | 密钥文件生成；Cookie AES 加密落库并可还原、库中无明文；提交转存任务；重复提交幂等；分享转存执行到 done；跨盘分片上传 + 校验 done；批次完成后清理夸克中转目录；目标已存在同名项标 skipped 不重复转存；未实测接口落 failed 且写「适配器接口待实测」；429 风控落 rate_limited 且标记凭据状态；403 落 auth_invalid |
| BR-3 整理与分类 | 电影按规则命名归类（`电影/欧美/星际穿越 (2014)/… - 1080p.mkv`）；剧集按季/集（`Season 01/… S01E03`）；未识别进未识别目录并落库 unmatched_item=1；文件实际移动到目标位；同源重复整理幂等 skipped；分类规则对照能识别未声明目录 |
| BR-4 元数据刮削 | 刮削写本地 NFO 与海报/背景图；NFO 含标题年份；zh-CN 缺字段回退 en-US；字段级锁定优先；出网不可达挂起且只告警一次、不写任何文件；恢复后队列自动续跑 |
| BR-5 入库与续期 | 入库写 `.strm` 并落 strm_link；入库任务幂等键不重复建行；续期窗口内 URL 不变 → unchanged；URL 变化 → 原子覆盖并记 renewed_at；403 → 降级且保留 `.strm`；状态机禁止跨级跳转 |
| BR-6 客户端接入 | 推荐地址 = 入口 + `/emby`；二维码数据 = 推荐地址；配置片段含地址与协议；客户端矩阵覆盖手机/PC/电视等 ≥3 类；`/emby/*` 路径校验通过、非 Emby 路径被拒 |
| BR-7 健康巡检 | 探测执行并落 probe_record；同故障 open 期间去重不重复推；告警推送通知通道；恢复推送恢复通知；通知首次失败重试成功；内外网探测结果冲突可识别 |
| BR-8 不变量守护 | 四项不变量执行、正常配置全 ok、取值来源留证写入 invariant_check；刮削开关被打开判 violated 并触发 critical 告警；读不到取值判 no_signal 不判 ok；一次性初始化写入留审计 |
| BR-9 容量 | 快照采集成功；覆盖 115 / 夸克 / 宿主盘 / 索引体积四目标；配额查询按 TTL 缓存不重复调用；配额超阈值触发告警 |
| BR-10 统一入口与认证 | 创建单账号并检出；正确口令登录签发会话、会话校验通过；错误口令拒绝；连续失败触发临时锁定；登出后会话失效；暴露面清单落库且含入口与 Emby 协议路径；登录成败均留日志 |
| BR-11 报告留存 | raw gzip 按日分档写盘 + derived 摘要；按日回看原始记录含原始值；按服务过滤回看；导出 json 与 markdown 健康摘要；报告主记录落库；配置快照脱敏凭据；快照 SHA 落库；快照差异可对比 |
| BR-12 迁移与回滚 | 迁移前配置快照可保存并回档读取（SHA 一致）；同快照自比无差异（回滚校验）；迁移快照不含凭据明文 |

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
