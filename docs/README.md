# 文档索引

## 目录结构

```
docs/
├── README.md                  本文档：索引与阅读顺序
├── current-state.md           现状测绘（2026-12-21，只读事实）
├── todo.md                    待办总表（待实测 / 待你拍板 / V 验证）
├── requirements/              业务需求
│   ├── prd.md                 【前端原型依据】需求整合版（页面级规格 + 状态字典 + 交互规范）
│   ├── v2.md                  业务需求 v2.1（业务基线）
│   └── v1.md                  业务需求 v1.0（历史，旁挂监控）
└── tech/                      技术方案
    ├── README.md              总览：议题清单、前置验证、缺口、进度看板
    ├── system-design.md       【整合版技术方案】架构 / 数据模型 / API / 流程 / 部署（单入口）
    ├── architecture.md        总架构：运行拓扑、逻辑分层、主干实体、播放链路、故障域
    ├── cross-cutting.md       跨能力域技术基线（运行形态、中枢进程、资源、可观测）
    ├── br-01-resource-discovery.md
    ├── br-02-transfer-copy.md
    ├── br-03-organize-classify.md
    ├── br-04-metadata-scraping.md
    ├── br-05-library-playback.md
    ├── br-05-workplan.md
    ├── br-06-client-onboarding.md
    ├── br-07-health-alerting.md
    ├── br-08-invariant-guard.md
    ├── br-08-emby-api-probe.md
    ├── br-09-capacity-quota.md
    ├── br-10-entry-auth.md
    ├── br-11-reporting-snapshot.md
    └── br-12-migration.md
```

## 阅读顺序

### 做原型 / 做设计（先看这两份）

1. [需求整合版 prd.md](requirements/prd.md) — 页面级原型规格、状态字典、交互规范、原型自检清单
2. [技术方案整合版 system-design.md](tech/system-design.md) — 架构、数据模型、API 清单、关键流程、部署与迁移

### 完整阅读顺序

1. [现状文档](current-state.md) — 现有栈是什么样
2. [业务需求 v2.1](requirements/v2.md) — 要做什么、遵守什么、做到什么算完成
3. [技术方案总览](tech/README.md) — 议题清单、前置验证项、进度
4. [技术方案 · 总架构](tech/architecture.md) — 一张图看完整系统怎么拼
5. [技术方案 · 跨能力基线](tech/cross-cutting.md) — 所有 BR 共用的技术决定
6. [技术方案 · 分能力](tech/README.md#5-分能力技术方案) — BR-1 到 BR-12 逐项
7. [待办总表](todo.md) — 还没结论、要实测或拍板的项

## 文档边界

| 文档 | 只写 | 不写 |
|---|---|---|
| `current-state.md` | 测绘到的事实 | 需求、方案 |
| `requirements/v2.md` | 业务能力、业务规则、业务验收 | 任何实现方式 |
| `tech/README.md` | 议题、验证项、缺口、进度 | 已定结论（结论落对应文件） |
| `tech/cross-cutting.md` | 跨 BR 的技术基线 | 单个 BR 的细节 |
| `tech/br-*.md` | 该项业务能力的技术方案 | 别的 BR 的内容 |

## 约定

- 业务文档的变更走 `requirements/v2.md` 修订；技术文档的变更只改 `tech/`，不改业务口径。
- 技术决策若影响业务结果（如降级承诺、验收口径），必须先改业务文档再改技术文档。
- 每个 `tech/br-*.md` 的状态在文首标注：⬜ 待定 / 🟨 进行中 / ✅ 已定 / ⛔ 被阻塞（写明被什么阻塞）。
