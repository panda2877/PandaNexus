# PandaNexus 生产 SSR 前端契约（暗夜机箱 · UI System 02）

> 约束：Go `html/template` SSR + 原生 CSS + 原生 JS，**无 Node、无框架、无构建链**（`docs/tech/cross-cutting.md` T-2.6）。
> 所有页面仍走原有表单 `POST` → 服务端 `303` 重定向（PRG）或 `GET` 筛选，不引入 WebSocket / SSE。

## 1. 模板覆盖机制（避免多人改同一文件）

- 每个页面的 HTML 放在 `internal/server/webui/pages/<页面名>.html`（纯文件内模板片段，**不要**写 `<html>/<head>/<body>`，外层由 `layout.html` 统一套壳）。
- 页面名与 `addPage` 名字一一对应：
  `login` `home` `search` `sources` `history` `transfers` `organize` `metadata` `library` `proxy` `health` `capacity` `onboard` `reports` `snapshots` `netdisk`（共 16 个，基础层已交付 `login`、`home`）。
- `s.render(w, r, name, nav, title, data)` 在渲染时**优先使用 `webui/pages/<name>.html`**，旧 `addPage` 字符串自动作为回退。子代理**不需要也不允许**去删旧 `addPage` 或改 `web.go` / `server.go` / `layout.html` / `app.css`（整合阶段由主代理统一清理旧字符串）。
- 需要补充视图字段时：只在你**专属拥有的 `.go` 文件**里改 view struct / handler，绝不改别的组负责的文件。

## 2. 布局与顶栏（layout.html 已提供，页面内不要重复写）

- 左侧机架分组导航（MASTER 00 / BUS-A 01-07 / BUS-B 08-09 / GUARD 10-13 / EXT 14），当前项 `.on` 由 `.Nav` 自动控制。
- 顶栏已含：运行状态（`SYS: OK / DEGRADED / CRITICAL`）、最近巡检时间 `PATROL`、版本号、当前用户名、退出表单。
- 页面顶部请写 `.ch-head` 区块（mono 眉标 `.ch-idx` + `<h1>` + 一句话说明 + 右侧操作按钮），再接内容面板。

## 3. 模板辅助函数（`uiTemplateFuncs()` 全局可用）

| 函数 | 用法 | 说明 |
|---|---|---|
| `uiZH` | `{{uiZH .State}}` | 英文状态转中文（`no_signal`→`无信号源` 等），未知或中文原样返回 |
| `uiBadge` | `class="{{uiBadge .State}}"` | 返回 `tl tl-ok` / `tl tl-warn` / `tl tl-crit` / `tl tl-pri` / `tl tl-ns`（已实测 class 空格不会被转义） |
| `uiLamp` | `class="{{uiLamp .Result}}"` | 返回 `lamp ok` / `warn` / `crit` / `ns` |
| `uiSq` | `<span class="{{uiSq .Result}}"></span>` | 返回 `sq ok` / `warn` / `crit` / `ns` 实心/空心方灯 |
| `uiWPct` | `<div class="meter-f" style="{{uiWPct .UsedPercent}}">` | 返回安全 CSS `width:X%`，限幅 0-100 |
| `uiBytes` | `{{uiBytes .Size}}` | int64 字节转人类可读 KiB/MiB/GiB |
| `uiPct1` / `uiPct2` | `{{uiPct2 .Ratio}}` | 格式化 `%.1f%%` / `%.2f%%`（参数是百分比数值本身） |
| `uiJoin` | `{{uiJoin .Genres ","}}` | 连接 `[]string` |
| `uiTime` | `{{uiTime .CreatedAt}}` | `MM-DD HH:MM` 短格式；空值给 `—` |

内置模板函数 `or`、`and`、`eq`、`ne`、`lt`、`ge`、`len`、`index`、`printf` 照常可用；空值建议写 `{{if .X}}{{.X}}{{else}}—{{end}}` 或 `{{or .X "—"}}`。**严禁打印 `%!f` 这类格式化残留。**

## 4. 现成 CSS 组件类（定义于 `webui/static/app.css`）

- **面板**：`.panel`（旧 `.card` 也兼容），头 `.p-head` + `.p-title` + `.p-meta`，身 `.p-body`，脚 `.p-foot`。
- **网格**：`.g2` / `.g3` / `.g4` / `.split-7-5` / `.split-3-2` / `.split-1-1` / `.form-grid` / `.form-row`。
- **章戳与灯**：`.tl tl-ok|tl-warn|tl-crit|tl-pri|tl-ns`（加 `tl-plain` 去掉方点）、裸灯 `.lamp ok|warn|crit|ns` + `<span class="sq ok|warn|crit|ns">`（`.sq ns` 是空心方框）。
- **按钮**：`.btn`（默认次键样式）、`.btn-pri`（信号橙主键，深字）、`.btn-danger`（红实底）、`.btn-ghost`、`.btn-sm`；裸 `<button>` 已自带样式。行内表单用 `<form class="inline" method="post" ...>`。
- **表单**：`.field` 包 `<label>` + `<input class="input">` / `select` / `textarea`（裸 `input`/`select`/`textarea` 也有样式）+ `.f-help` / `.f-err`。凭据输入用 `type="password"` 且**留空、不回显原值**，placeholder 说明「只写加密存储，不回显」。
- **表格**：外层 `<div class="tbl-wrap"><table>...`（`.panel` 自带横向滚动）；表头 `th` mono 小字；数字列 `class="num"`；主行 `.u-name`、副行 `.u-sub`、序号 `.u-idx`。
- **提示**：`.alert-bar`（加 `ab-ok` / `ab-crit` / `ab-info` 变体），成功消息 `.alert-bar ab-ok`，错误消息 `.alert-bar ab-crit`（也可用 `.err`）。
- **专用组件**：`.bus-canvas` + `.bus-grid` + `.xpt`（`.is-ok/.is-warn/.is-pri`）；`.readout` + `.ro`（共享边框读数带）；`.lock-list` + `.lock`（`.broken` 为红）；`.log-row`（`.log-t` `.log-lv` `.log-msg`）；`.cap-grid` + `.cap-cell` + `.meter` + `.meter-f` + `.meter-ticks`；`.src-strip`（左侧 `.src-gutter` 通道竖标 + `.src-body`，失败加 `.fault`）；`.kv` 定义列表；`.empty` 空态；`.tabs`（链接加 `.on` 表示当前 tab）；`pre.codeblock`。
- 颜色变量：`--bg` `--card` `--muted` `--fg` `--fg-2` `--mut-fg` `--border` `--border-strong` `--primary` `--ok` `--warn` `--crit` `--ns`。
  若页面需要少量局部布局 `<style>`，**只能用上述 `var(--...)`，禁止新增硬编码 hex 色值**（主代理整合后跑反 AI 套路与调色板检查）。

## 5. 原生 JS 增强（`app.js` 已自动绑定）

- `data-confirm="确认解绑？"` 写在 `<form>` 或 `<button>` 上 → 提交/点击前弹 `confirm` 二次确认（解绑账号、全部重刮、危险删除等必加）。
- `data-copy="要复制的文本"` 或 `data-copy-ref="#选择器"` 写在 `<button type="button">` 上 → 复制按钮，自动提示「已复制」。
- 移动抽屉已由 `data-drawer-toggle="pnRack"` 自动处理。
- 页面自带的局部交互（如 115 扫码二维码轮询 `GET /netdisk/p115/qr/status`、快照 diff 参数选择）可以写在页面 HTML 末尾的原生 `<script>` 中，但基础功能在无 JS 时表单也应可用；不要写外部 CDN 脚本。

## 6. 全局业务红线（PRD §9 / §11）

- 搜盘**按来源分组、不跨源排序**；失败来源保留组位；已在库标记；分享「转存」/ 磁力「离线到 115」/ 百度仅「复制链接」。
- `no_signal` 显示「无信号源」，**绝不显示 `0` 或 `0.0%` 冒充**；无数据写明确中文空态。
- 媒体库**只展示换链地址或说明，绝不展示 115 直链原文 / sign= / Cookie / Key**。
- 不变量 INV-1..4 展示字段路径、取值与读取时间；AstrBot `enabled:false` 时明示「通道未启用，未外发」，不要渲染「推送成功」。
- 不出现：网页播放器、多用户/角色、TOTP、订阅追更（BR-13）、可执行的迁移按钮（BR-12 只读挂起）。
- 触屏/窄屏不破版：宽表格放 `.tbl-wrap` 内滚动，页面本身不得横向溢出；键盘焦点环由 CSS 提供。
