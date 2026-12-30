# BR-12 迁移与切换 · 技术方案

| 项 | 内容 |
|---|---|
| 状态 | ⏸ 挂起（2026-12-31 用户定：当前阶段只在公网服务器 xibei16g 部署，不迁盒子；**迁移前开发侧已全部收口，无剩余代码/功能待办**；实现能力已验证并完成真机烟测（快照/回滚预案/目录摘要/进度指纹与保留率/路径失配检查/规则导出导入 + `pandanexus migrate` CLI，verify BR-12 共 14 条断言，全量 PASS=221 FAIL=0，已部署 xibei16g），待用户主动提出迁移后按本文档执行实际迁移动作） |
| 业务需求 | [BR-12 迁移与切换](../requirements/v2.md#br-12-迁移与切换) |
| 相关议题 | T-4.3 Emby 数据迁移、T-4.4 分类规则迁移、T-4.5 代理配置迁移、T-4.6 回滚机制、T-1.1 宿主系统 |
| 前置验证 | **V-3 观看记录与收藏可跨实例迁移** |
| 阻塞于 | 缺技术信息 4（代理订阅地址） |

## 业务约束（不可违反）

- BR-12.1 媒体库、观看记录、收藏、用户账号整体迁移，迁移后观看进度可续
- BR-12.2 目录结构与路径保持一致，避免路径失配
- BR-12.3 迁移前生成现状快照，可用于回滚
- BR-12.4 提供回滚预案，切流失败能回到旧环境
- BR-12.5（P1）迁移演练在非生产环境先行，演练报告作为验收材料
- BR-12.6 旧环境在验收通过前保持可运行，不做破坏性下线
- BR-12.7 迁移范围：媒体库、观看记录、收藏、用户、分类规则、代理配置与订阅、文件共享设置
- 验收：BR-A10 进度与收藏保留率 100%；BR-A11 路径失配条目数 0
- 目标宿主为 Debian/Ubuntu 标准发行版（决策记录第 2、3 轮）

## 技术方案

### 1. 顺序（决策：默认方案）

**旧环境保留可回滚；验收通过才下线。**

```
1) 现状快照（旧环境配置导出 + Emby 数据备份）→ 可回滚
2) 新宿主初始化（Debian/Ubuntu + 编排 + 中枢 + 入口网关 + 代理）
3) 迁移数据（见下表）
4) 演练在非生产环境先行（BR-12.5）→ 出演练报告
5) 切流（frp 入口切到新宿主）
6) 验收（BR-12.1 / BR-12.2 / BR-A10 / BR-A11）
7) 下线旧环境（仅在验收通过后）
```

### 2. 迁移范围与手段（BR-12.7）

| 对象 | 迁移手段 |
|---|---|
| Emby 用户、观看记录、收藏 | **Emby 配置目录整体搬**（含数据库），V-3 验证跨实例可续 |
| 媒体库 | 库目录结构与路径保持一致（BR-12.2）；`.strm` 由新中枢按 BR-5 重新生成并校验 |
| 分类规则 | 导出现有二级分类规则配置 + 重校准（BR-3 已定） |
| 代理配置与订阅 | 从现有 OpenClash 配置导出（**缺技术信息 4，需用户提供订阅地址**） |
| 文件共享设置 | 导出 Samba / NFS 配置（存废见 T-1.5） |

### 3. 回滚（BR-12.4）

- 回滚 = 恢复现状快照 + 把 frp 入口切回旧环境。
- 旧环境全程未破坏（BR-12.6），回滚不依赖重建。
- 演练时验证一次回滚动作本身。

### 4. 迁移窗口（决策：默认）

- 一次切换，选低峰时段（凌晨），可接受 1–2 小时停机；具体时间待定。
- 不做长期双跑（避免地址冲突与配置漂移）。

### 5. 验收口径

- BR-A10：观看进度可续、收藏可见（逐项抽查，保留率 100%）
- BR-A11：路径失配条目数 0
- 演练报告作为验收材料（BR-12.5）

### 6. 实现落地（2026-12-31，代码能力就绪；实际迁移未启动）

> 按用户决定（当前只在 xibei16g 部署、不迁盒子），**只落地可复用的迁移/回滚工具与离线断言**，不执行任何实际迁移；全部操作对旧环境只读。

| 能力 | 实现 | 说明 |
|---|---|---|
| 迁移前现状快照（BR-12.3） | `internal/report/migration.go`（`MigrationSnapshotInput` / `BuildMigrationSnapshot` / `MigrationSnapshotFromStore`）+ `report.Service.SaveSnapshot`（落 `config_snapshot`、算 SHA） | 复用 BR-11 脱敏（键名 cookie/password/secret/token/apikey/webhook 一律 `***`），文本层再擦 `cookie=...` 等赋值；覆盖中枢配置、Emby 不变量开关与库路径、暴露面、分类规则、代理摘要、Emby 数据摘要、文件共享摘要 |
| Emby 配置目录摘要 | `internal/embyclient/migrate.go`：`ConfigDirDigest` / `ConfigDirDigestWithOptions` | 逐文件 sha256 + 排序树摘要，默认排除 cache/log/logs/transcodes；空目录报错 |
| Emby 观看进度/收藏（V-3 / BR-A10） | `internal/embyclient/migrate.go`：`ExtractProgress`（只读 GET `/Users` + `/Users/{id}/Items` 分页）、`ProgressDigest`（按 `(UserID, ItemID)` 稳定排序）、`DiffProgress`（missing/changed/extra）、`RetentionRate`、`BuildRetentionReport` | 保留率 `Matched / BeforeCount`（BeforeCount=0 记 1.0）；API Key 只在 `X-Emby-Token` 头、错误文本打码；`ReadApiKeyFromAuthDB` 可在 `emby.api_key` 为空时从 authentication.db 取回 |
| 分类规则迁移（T-4.4） | `internal/organize/rules_export.go`：`ExportRules` / `WriteRulesFile`（临时文件+fsync+rename 原子写）/ `ImportRules`（事务全量替换幂等） | 规则数据源为 DB `organize_rule` |
| 路径失配检查（BR-12.2 / BR-A11） | `internal/library/pathcheck.go`：`CheckPaths`（root/rel 越界、.strm 存在/可读/非空、redirect `/play/<pickcode>`、Emby 库路径边界）、`ScanPaths`（复用 store 行）、`SummarizePathIssues`；CLI `translateEmbyPaths` 按 `emby.media_mount` 把 Emby 容器内库路径（如 `/media/电影`）映回宿主媒体根（`/opt/pandanexus/media/电影`）再比较 | 失配 Kind：`invalid_root`/`media_root`/`invalid_rel_path`/`strm_missing`/`strm_unreadable`/`strm_empty`/`redirect_mismatch`/`emby_library_path` |
| 回滚预案（BR-12.4 / BR-12.6） | `internal/report/migration.go`：`BuildRollbackPlan`（6 步，全部 `ReadOnlyOnOldEnv=true`，含 `DiffSnapshots` 差异清单）+ `RollbackPlanMarkdown` | 步骤：停新宿主 → 基线快照还原新宿主配置 → 核对快照差异 → frp 入口切回旧环境 → 只读校验旧环境 healthz/api/v1/health 与快照 SHA → 确认旧环境保持可运行且零写 |
| 迁移运行记录 | `internal/store/ext_migration.go`：`migration_run` / `migration_check`（`CreateMigrationRun` / `FinishMigrationRun` / `AddMigrationCheck` / `ListMigrationRuns` / `ListMigrationChecks`） | CLI 每次执行都落一条运行记录，验收断言落 `migration_check` |
| 运维 CLI | `cmd/pandanexus/migrate.go`：`migrate --action snapshot|rollback-plan|emby-digest|emby-progress|progress-diff|path-check|rules-export|rules-import|runs` | `progress-diff` 低于 `--min-rate`（默认 1.0）返回非 0；`path-check` 失配 >0 返回非 0 |
| 离线断言 | `cmd/pandanexus/verify.go` `verifyBR12` | 共 14 条：快照保存回读/自比无差异/不含凭据明文、回滚预案旧环境零写、进度指纹摘要稳定与保留率 100%（BR-A10）、保留率下降并列出差异字段、配置目录摘要稳定排除 cache、路径对齐/缺失/媒体根不一致/rel 越界（BR-A11）、Emby 容器路径经 media_mount 映回宿主根后口径一致、规则导出幂等导入/原子文件回读、迁移运行记录回读、任意敏感键脱敏（全量 verify：PASS=221 FAIL=0） |

CLI 用法：

```bash
pandanexus migrate --config /opt/pandanexus/config.yaml --action snapshot [--emby-dir /var/lib/emby] [--share-config /etc/samba/smb.conf] [--json]
pandanexus migrate --config /opt/pandanexus/config.yaml --action rollback-plan --baseline 1 [--current 2] [--out rollback.md] [--format md|json]
pandanexus migrate --config /opt/pandanexus/config.yaml --action emby-digest --dir /var/lib/emby [--exclude cache,logs] [--json]
pandanexus migrate --config /opt/pandanexus/config.yaml --action emby-progress --out before.json [--emby-auth-db /var/lib/emby/data/authentication.db]
pandanexus migrate --config /opt/pandanexus/config.yaml --action progress-diff --before before.json --after after.json [--min-rate 1.0] [--json]
pandanexus migrate --config /opt/pandanexus/config.yaml --action path-check [--root /opt/pandanexus/media] [--expect-redirect] [--json]
pandanexus migrate --config /opt/pandanexus/config.yaml --action rules-export --out rules.json
pandanexus migrate --config /opt/pandanexus/config.yaml --action rules-import --file rules.json
pandanexus migrate --config /opt/pandanexus/config.yaml --action runs [--limit 30] [--json]
```

尚未落地（属实际迁移时动作，不在本次范围）：真实宿主切换与 frp 切流、Emby 配置目录整体搬、代理配置/订阅导出（缺技术信息 4）、V-3 真机实测、演练环境执行。

真机烟测（2026-12-31，xibei16g，commit `2eb9a7d`）：`migrate --action snapshot` 落快照 id 6（sha `4b130027…`）；`emby-digest --dir /opt/pandanexus/data` 得 tree_digest `def1982d…`（13 文件 / 23,968,959 字节）；`emby-progress` 采到 182 条观看/收藏指纹（digest `ebcbf4ce…`），同文件 `progress-diff` 保留率 100%（182/182，BR-A10 ok）；`path-check` 扫描 182 条 .strm，mismatch=0（BR-A11 ok；首次烟测曾因 Emby 容器库路径 `/media/*` 与宿主媒体根 `/opt/pandanexus/media` 口径不一致报 182 条 `emby_library_path`，已补 `translateEmbyPaths` 修复并复验）；`rules-export` 导出 10 条分类规则；`rollback-plan --baseline 5` 生成含差异清单的 6 步只读回滚预案；`runs` 回读各 phase 运行记录与 `migration_check` 明细。

## 关键决策记录

| 决策 | 备选 | 结论 | 理由 |
|---|---|---|---|
| 迁移顺序 | 直接切换 / 旧环境留可回滚 | **旧环境留作回滚，验收通过才下线** | 用户认同（默认方案） |
| 窗口形态 | 双跑 / 一次切换 | **一次切换，低峰时段，可接受 1–2 小时停机** | 默认方案 |
| Emby 数据迁移 | 分项导出 / 配置目录整体搬 | **配置目录整体搬** | 最稳，V-3 验证可续 |
| 演练 | 直接上生产 / 先演练 | **非生产环境先演练（BR-12.5）** | 已定要求 |

## 未决问题

- [ ] 观看记录与收藏跨实例可续（V-3 实测）——本机单实例内指纹采集/对比/保留率工具已就绪并烟测 182/182，跨实例迁移实测仍待实际迁移
- [ ] 现有代理订阅地址与规则集来源（缺技术信息 4 / U-3）
- [ ] 迁移窗口具体时间（U-4）
- [ ] 非生产演练环境（用哪台机器 / 是否复用旧环境快照，U-5）
- [ ] 实际迁移执行（Emby 配置目录整体搬、切流 frp、验收后下线旧环境）与演练报告（BR-12.5，P1）

## 风险

- 进度与收藏丢失后难以补偿（先快照 + 可回滚）
- 迁移期间地址冲突（不做双跑）
- 分类规则口径变更（BR-3 的重校准）与迁移同时进行会难以归因
