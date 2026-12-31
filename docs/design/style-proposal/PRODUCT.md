# PRODUCT.md

## What it is
PandaNexus 影音中枢是个人自用的影音调度与后台中枢（Web 管理台 + 串行任务系统），把找片、转存到 115、整理分类、TMDB 刮削、写 `.strm` 入库、302 换链播放串成一条信号总线，并把静默故障与四条架构不变量放在台面上。

## Target audience
- 单一运营者本人（示例账号 `panda`），技术背景强，在桌面浏览器做巡检排障，手机端应急查看。
- 核心心智：像看一台播出切换台一样看中枢。哪一路信号断了、哪道联锁没合上、播放旁路是否在线，一眼可读。

## Brand voice
Technical / Bold / Precise

## Key messages
- 中枢就是信号总线：六段节点有明确流向，每段输入与输出状态可见。
- 四条不变量是硬件联锁：INV-1 至 INV-4 直接挂在总线面板，带 API 取值来源。
- 播放独立于控制面：旁路总线（gateway 302 换链直连 115）把 D-2 架构决策画在明面上。

## Anti-references
- 反上一版 SaaS 模板感：藏青圆角卡片、胶囊圆点徽章、四张 KPI 白卡、蓝紫渐变、通用线性图标菜单。
- 反装饰堆砌：不做霓虹赛博发光、毛玻璃、花哨入场动画、伪终端刷屏日志。
- 不碰业务红线：不跨源排序搜盘结果；无信号不显示 0；不回显 Cookie/Key/直链原文。

## User-provided facts
- Source: user: 流程与页面规格以 docs/requirements/prd.md 为准，接口字段与数据结构以 docs/tech/system-design.md 为准。
- Source: user: 用户反馈第一版浅色 SaaS 管理台风格「太ai了，能不能风格化一点」，本轮改为强风格化的广播总线/播出矩阵语言。
- Source: user: 品牌基础图标 assets/icon.svg 原色为 #0891B2（本轮品牌动作色改走 CSV 信号橙 #EA580C，保留青蓝作辅助识别）。
- Source: user: 状态语义遵循 PRD 绿 ok、黄 warning/降级、红 critical/失效、灰无信号源（暗色下用高对比 LED 亮绿/琥珀黄/亮红/暖灰表达）。
- Source: user: 真机数据与原型示意口径：媒体库 182 条（基线 182/182 对应 100%），刮削命中率 99.45%（本页用 181/182 演示单条降级场景 99.45%），不变量 4/4，启用来源 16 个。
- Source: user: 容量数据与示意值：115 总量约 66.4 TiB（演示已用 18.6 TiB 占 28% 剩 47.8 TiB）、夸克总量约 6 TiB（演示已用 0.72 TiB 占 12% 剩 5.28 TiB）、宿主盘 63.19 GB 已用 25.7% 剩 41.3 GiB、库索引 2.9 MiB（182 个 strm、409 个文件）；容量阈值 80% warning、90% critical。
- Source: user: 周期与配额参数：巡检 alive 60s、function 5min、deep 10min，不变量 60s；会话 7 天；口令至少 8 位；登录 15 分钟窗口失败 5 次锁定。
- Source: user: 留存策略 raw 7 天、摘要 90 天、总量 200 MB；内存预算不超过 300 MB（实测约 38 MB）。
- Source: user: 原型允许假数据（prd.md 原型使用提示第 4 条），所有示意样机统一标「原型示意数据」。

## Missing facts
- 暗色与暖纸两套基调最终选哪套作为默认生产皮肤: 已定「暗夜机箱」（2026-12-31 用户拍板，已落地到生产 SSR）。
- 是否保留 icon.svg 青蓝作为品牌色: [NEEDS INPUT]（本轮暂以信号橙为主动作色）。

## Working assumptions
- 保留 PRD 左侧分组导航结构，但外观改成带数字编号的机架菜单。
- 总览第一视觉重心由 KPI 四宫格改为六段总线路由拓扑 + 共享边框读数带。

## Scope & Approval
- Scope: 风格化版本风格页（总览整页样板、搜盘通道样板、色板字体、状态章戳字典、组件与空错态、双主题切换）。
- Approval: 用户要求直接改得更风格化，按 Batch 方式直接交付成品供评审。
