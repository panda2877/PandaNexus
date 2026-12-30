# PandaNexus · 项目级 Agent 铁律

> 本文件对本仓库的所有 Agent 会话生效（pi / Claude Code / Codex / Antigravity 等任何在本仓库工作的 agent 都必须遵守）。与全局 AGENTS.md 冲突时，本项目内以本文件为准（仅限项目事务）。

## 铁律：默认在 xibei16g 部署验证（2026-12-28 用户定）

1. **当前部署与验证目标只有一台：`xibei16g`（公网 Debian 服务器，systemd 服务 `pandanexus`，`/opt/pandanexus`，仅绑 `127.0.0.1:8080`）。**
2. **在用户明确要求迁移到盒子之前，只允许在公网服务器（xibei16g）部署**；不得部署到盒子或任何其他环境（2026-12-30 用户重申）。
3. **在用户明确声明切换目标之前，一律默认：任何代码/配置改动完成后，都要在开发机交叉编译 linux/amd64 并部署到 xibei16g 验证（healthz、/api/v1/health、相关页面/API 实测）。** 不允许以「等盒子」「先不管部署」为由搁置验证，也不允许主动提「先不管盒子」。
4. 「迁移到 8G 盒子」相关话题只有用户主动提起时才讨论；用户未声明前**不要再提盒子**。
5. 部署步骤与验证命令见 [deploy/README.md](deploy/README.md)（构建 → scp 成 `.new` → 原子替换 → `systemctl restart` → healthz / api/v1/health / 页面实测）。真实 `config.yaml` 里的密钥不得被 example 覆盖。
6. 部署对象必须是**已提交、全量测试通过的主干内容**；工作区里其他流程的未提交 WIP 不得一起打包部署（用 `git archive HEAD` 或干净 checkout 构建）。
7. 每次部署后在 `docs/todo.md` 记录部署版本（commit / 日期 / 验证结果）。

## 其他项目约定

- 文档口径以 `docs/requirements/`（业务）与 `docs/tech/`（技术）为准；改动落地后同步回填对应文档与 `docs/todo.md`。
- 子代理编排一律走 T3 Code 的 `delegate_task`（worktree 隔离、显式 provider/model），见全局 `~/.pi/agent/AGENTS.md`。
- 凭据（115/夸克 Cookie、TMDB Key 等）不进仓库；真实配置只在 xibei16g 的 `config.yaml` 或加密凭据库里。
