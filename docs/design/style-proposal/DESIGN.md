# DESIGN.md - Visual System

## Brand
- Name: PandaNexus 影音中枢
- Concept: Broadcast Signal Bus（播出切换台总线 + 放映机房台账）
- Voice: Technical, Bold, Precise
- Anti-patterns: SaaS 蓝白圆角卡、药丸徽章、四宫格 KPI、紫蓝渐变、玻璃拟态、通用线性图标堆砌、霓虹赛博发光。

## Dials
- DESIGN_VARIANCE: 7 (非对称版式、超大编号与 mono 铭牌、总线拓扑跨接图，但仍保持网格秩序)
- MOTION_INTENSITY: 2 (仅物理键帽按压与颜色反馈，无滚动劫持)
- VISUAL_DENSITY: 7 (数据密集但靠硬分隔线与留白分区，不靠一摞独立圆角卡)

## Color System
Source row: colors.csv 第 116 行 `Calculator & Unit Converter`（暖石黑机箱底 #1C1917 + 暖面板 #262321 + 信号橙 #EA580C，非蓝黑冷调）

Exact CSV row tokens (Dark chassis default):
- Primary: #EA580C (信号橙：品牌铭牌、跨接激活态、主行动按钮底色)
- On Primary: #1C1917 (注：CSV 原写 #FFFFFF，实测白字在 #EA580C 对比度仅 3.56:1，改用深墨字 #1C1917 达 4.91:1 满足 WCAG AA；属 documented derivation / Source: user 可访问性修正)
- Secondary: #F97316 (仅高亮刻线与次级强调，不作普通正文)
- On Secondary: #1C1917
- Accent: #EA580C (与 Primary 同源，动作与激活专用，不承担 warning 语义)
- On Accent: #1C1917
- Background: #1C1917
- Foreground: #F8FAFC (取自 CSV 常用亮色；正文白，对比度 16.71:1)
- Card: #262321 (机架面板底色)
- Card Foreground: #F8FAFC
- Muted: #2C1E16 (深暖凹槽底色)
- Muted Foreground: #A8A29E (CSV 内暖灰，取代偏冷 #94A3B8；在 #262321 上对比度 6.19:1，derived from warm neutral)
- Border: #44403C (CSV 内暖灰硬线，用于 1px 面板框与分隔；原 row Border 为 rgba(255,255,255,0.08)，此处用实色 token 便于 SSR 统一)
- Border Strong: #57534E (derived from #44403C 加亮一档的输入框边；同 derivation 组)
- Destructive: #DC2626 (危险实色按钮底)
- On Destructive: #FFFFFF (在 #DC2626 上对比度 4.83:1)
- Ring: #EA580C
- 深机身文字次色: #D6D3D1 (CSV 暖灰，在 #262321 上对比度 10.48:1)

LED status tokens on #262321 (Source: user prd.md 状态语义 + derived from CSV 状态色):
- OK (derived from #22C55E): 文字与灯 #4ADE80 (对比度 8.96:1) / 实色灯与进度条 #22C55E
- Warning (derived from #F59E0B): 文字与灯 #FBBF24 (对比度 9.35:1) / 刻度 #F59E0B
- Critical (derived from #DC2626 / #EF4444): 文字与灯 #F87171 (对比度 5.65:1) / 实色危险 #DC2626
- No signal: 文字 #A8A29E (6.19:1)，图形用空心方框（不点灯）

Light Paper theme (data-theme="paper"，一键切换；derivation from row 116 inversion):
- Background: #F5F1E8 (derived from warm paper inversion of #1C1917)
- Card / Badge surface: #FFFFFF (纯白墨块，保证状态字对比度)
- Foreground: #1C1917 (直接复用 row 116 的 #1C1917 作墨色，对比度 17.49:1)
- Secondary text: #44403C (复用 row 116 Border Strong 实色 #44403C，在 #FFFFFF 对比度大于 8:1)
- Muted fill: #EFEAE0 (derived from #F5F1E8 略深一档的纸色)
- Border: #1C1917 (墨线 1px 实框；内部次分隔可用 #44403C)
- Primary / Ring: #EA580C（深墨字 #1C1917 on #EA580C 4.91:1 不变）
- Paper status text (在 #FFFFFF 上均大于 5:1): OK #15803D (5.02:1)、Warning #B45309 (5.02:1，更醒目处可用 #78350F)、Critical #B91C1C (6.47:1)、No signal #44403C

Brand cyan legacy token:
- Brand Cyan: #0891B2（沿用 assets/icon.svg 原品牌图标色，Source: user，本版仅作档案标记不主用）

## Typography
Source row: typography.csv 第 9 行 `Developer Mono`（JetBrains Mono + IBM Plex Sans）
- Heading Font: JetBrains Mono (用于英文铭牌、编号、跨接节点代号、大读数与指标数字；中文标题自动回退 PingFang SC / Noto Sans SC 粗体)
- Body Font: IBM Plex Sans (中文回退 PingFang SC, Microsoft YaHei, system-ui, sans-serif)
- CSS Import: @import url('https://fonts.googleapis.com/css2?family=IBM+Plex+Sans:wght@300;400;500;600;700&family=JetBrains+Mono:wght@400;500;600;700&display=swap');
- Display: JetBrains Mono 700 32px tracking -0.03em leading 1.2（大读数 36px 同级）
- H1: PingFang SC / Noto Sans SC 700 22px tracking 0 leading 1.35（中文标题用黑体粗字与 mono 编号并置）
- H2: PingFang SC / Noto Sans SC 700 17px tracking 0 leading 1.4
- H3: JetBrains Mono 700 14px tracking 0.02em leading 1.4（或中文 600 14px）
- Body: IBM Plex Sans 400 14px leading 1.6（class text-sm）
- Table: IBM Plex Sans 400 12.5px 至 13px leading 1.5，数值列 `font-variant-numeric: tabular-nums`
- Small/Caption: IBM Plex Sans 500 12px leading 1.4（class text-xs，最小不低于 11.5px 且仅限非关键编号）
- Mono/Code: JetBrains Mono 12px（路径、端口、pickcode、API 字段）
- Type utility classes: text-xs (12px), text-sm (14px), text-base (16px), text-lg (17px 700), text-xl (22px 700), text-2xl (28px 700 mono)

## Spacing & Grid
Base unit: 4px
Scale: 4, 8, 12, 16, 20, 24, 32, 48
Guide outer max-width: 1280px，左右 padding 24px（窄屏 14px）
Breakpoints: 平板/抽屉分界 980px，窄屏网格折叠 640px
- `< 980px`: 侧栏收起为机架抽屉；总线拓扑由 6 列改 3 列；总览双栏改单栏
- `< 640px`: 总线拓扑改 2 列并隐藏横向贯穿轨道线；读数带改 2x2 内分格；表单纵向堆叠；表格容器内横向滚动，页面整体零横向溢出

## Radius (Shape Consistency Lock)
- 全局硬角工业风：Cards / Panels = 2px；Buttons / Inputs = 2px；状态章戳与铭牌 = 0px（纯直角）。
- 任何圆形都不使用；连状态灯也是方形 tally LED（7px 方块，无信号为空心的方块）。

## Elevation
- Dark 模式不用柔和扩散阴影：面板靠 `1px solid #44403C` 与顶部 2px 色条（状态条）分层。
- 仅抽屉/浮层使用 `0 12px 32px rgba(0, 0, 0, 0.45)`。
- Paper 模式在重点面板上用硬投影 `4px 4px 0 #1C1917`（无模糊半径，印刷版画感）。

## Motion
- Hover: 160ms ease-out（背景色/边框色切换）
- Active/Press: 100ms ease-out（实体键帽 `translate(1px, 1px)` 按压位移）
- Reduced motion: `prefers-reduced-motion: reduce` 下所有 transition/animation 关闭，骨架屏静止。

## Component Patterns
- Nameplate: 左上信号橙方块 `PN` + mono 品牌大字 `PANDANEXUS` + 小字 `ROUTING CORE`。
- Rack menu (侧栏): 不用通用图标，用 `00` 至 `14` 两位 mono 序号 + 中文名，分组眉标写 `BUS-A / 入库链路` 这类总线代号；待处理项右侧是方形计数块或 LED 方灯。
- Signal Bus Topology (总线拓扑): 六段跨接节点 XPT-01..06，每个节点顶部 3px 状态灯条，底部贯穿一条 2px 硬轨道连接；下方独立一条虚线绿框旁路总线 `BYPASS`，标 `gateway 独立进程 / 302 换链`。点击节点跳对应模块。
- Readout Strip (读数带): 一块共享外框的大面板，内部用 1px 竖线分成 4 格，绝不拆成四张独立圆角卡；超大 mono 数字 + 小字状态码。
- Interlock Bars (四道联锁): INV-1..4 做成左侧 4px 粗色条 + 方框章戳的横条，底部 mono 写明读取 API/字段与校验时间。
- Tally tag (状态章戳): 0px 直角、1px 当前色描边（`border-color: currentColor`）、7px 方形 LED 前缀（无信号为空心方块）、mono/中文混排文字。
- Source channel card (搜盘来源): 左侧或顶部带 `CH-01` mono 通道号，失败通道整框改红描边并保留 `SOURCE FAULT` 标签；已在库盖方框章戳。
- Forms & Buttons: 标签 mono 小号在上；输入框 2px 圆角 + 1px 实边；按钮方角硬边，主键信号橙底深墨字。
- Tables: 表头凹槽底 `var(--muted)` + mono 列名，行分隔 1px 实线，行号或主键用 mono；在窄屏容器内滚动不破版。

## Accessibility
- 状态均带文字，不仅靠颜色；方灯实心=有信号，空心=无信号。
- 对比度：暗色正文 14.9:1 以上、次要字 6.19:1、状态字最低 5.65:1；亮色正文 17.49:1、状态字大于 5:1。
- 键盘 `:focus-visible` 统一 2px 橙色外描边；抽屉支持 Esc 关闭与 `aria-expanded`。
