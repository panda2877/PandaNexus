# EVIDENCE.md

| Claim | Source | Confidence | Allowed wording | Usage |
|-------|--------|------------|-----------------|-------|
| 媒体库 182 条与基线 182/182 | prd.md BR-A4 / BR-A5（2026-12-31 xibei16g 实测） | high | 「182」「182/182」，标示意数据 | 总览读数带 |
| 99.45% | prd.md A4 命中率值，本页借作 181/182 换链示意值 | medium | 「99.45%」且标示意数据 | 可播比例读数 |
| 不变量 4/4 | prd.md BR-A7 当前 4/4 ok | high | 「4/4」 | 联锁面板 |
| 启用来源 16 个 | system-design.md 2.1（config 口径 16 个） | high | 「16 源」 | 找片节点 |
| 14 成功 2 失败 | PRD 允许假数据，本次风格演示示意值 | medium | 标「示意数据」 | 搜盘与来源节点示意 |
| 115 66.4 TiB、18.6 TiB、28%、47.8 TiB | PRD 总量真机值 + 演示用假数据 | medium | 标「示意值」 | 容量电平表 |
| 夸克 6 TiB、0.72 TiB、12%、5.28 TiB | PRD 总量真机值 + 演示用假数据 | medium | 标「示意值」 | 容量电平表 |
| 宿主盘 63.19 GB、25.7%、41.3 GiB | prd.md 6.12 真机示例 | high | exact values | 容量电平表 |
| 库索引 2.9 MiB、182、409 | prd.md 6.12 真机示例 | high | exact values | 容量电平表 |
| 版本号 859fc83 | 本地 git HEAD 短 SHA | high | 「859fc83」 | 机架版本标签 |
| 企业级 SLA 99.99% | missing | 0 | MUST NOT USE | none |
