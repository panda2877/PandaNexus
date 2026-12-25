<img src="assets/icon.svg" width="64" height="64" alt="">

# PandaNexus

个人娱乐影音管理中心。目标是把现有这套「115 网盘 → MoviePilot → STRM → Emby 302」链路上的静默故障变成显式信号。

## 文档

完整索引与阅读顺序见 [docs/README.md](docs/README.md)。

| 文档 | 内容 |
|---|---|
| [现状文档](docs/current-state.md) | 现有栈的完整测绘：硬件、宿主、网络、容器、应用、存储、出网、客户端，以及已确认的不一致与待补充的空白 |
| [业务需求 v2.1](docs/requirements/v2.md) | 新系统的业务能力、业务规则、业务验收标准、业务风险 |
| [技术方案](docs/tech/README.md) | 技术议题清单、动手前必须验证的假设、还缺的技术信息、分能力进度看板 |
| [总架构](docs/tech/architecture.md) | 运行拓扑、逻辑分层、主干实体 `media_item`、播放链路（302 直连 115）、故障域矩阵 |
| [跨能力技术基线](docs/tech/cross-cutting.md) | 所有 BR 共享的技术基线：运行形态、中枢进程、资源与可观测 |
| [分能力技术方案](docs/tech/README.md#5-分能力技术方案) | BR-1 到 BR-12 各一份，逐项确定技术方案 |
| [待办总表](docs/todo.md) | 待实测、待拍板、动手前必须验证的假设 |
| [需求文档 v1.0](docs/requirements/v1.md) | 初版需求文档，定位为「旁挂监控」，保留作历史 |

## 现状速览

| 项 | 值 |
|---|---|
| 宿主 | 192.168.1.180，iStoreOS，8G，主机名 d1c2f92e4aa3 |
| 应用 | MoviePilot 13000 / 13001 / 18096，Emby 8096，1Panel 10086，OpenList 5244，PanSou 8081，Sun-Panel 3002，qBittorrent 8080 |
| 媒体实体 | 115 网盘，盒子本地只存 STRM 索引 |
| 代理 | 盒子 Clash 为 MoviePilot 刮削提供 TMDB 出口，109 节点 |
| 公网 | frpc 出向连公网 frps |

Created in [T3 Code](https://t3.codes).
