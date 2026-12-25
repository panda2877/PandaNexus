# STRM 链路服务器验证手册（V-1 / M-6）

> 状态：工具已写好（`pandanexus probe`，本机自测全过），**待在服务器/盒子恢复后实测**。
> 依据：`docs/tech/br-05-library-playback.md` §2.3（M-6 字段）、§4.2（续期分支）、§8（V-1 判据）。
> 约束：**只读、低频**。不批量探测直链、不并发扫描全库（BR-R1、宿主限流敏感）。

## 0. 编译与上传

```bash
# 在开发机交叉编译（盒子是 linux，按实际架构选 amd64 / arm64）
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/pandanexus-linux-amd64 ./cmd/pandanexus
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o bin/pandanexus-linux-arm64  ./cmd/pandanexus

scp bin/pandanexus-linux-amd64 root@192.168.1.180:/tmp/pandanexus
ssh root@192.168.1.180 'chmod +x /tmp/pandanexus && /tmp/pandanexus version'
```

## 1. 先自检工具本身（不碰真环境）

```bash
# 起假 CDN（本机/盒子的回环即可），并把示例直链写成 .strm
/tmp/pandanexus probe serve --addr 127.0.0.1:18888 --ttl 30m --emit-strm /tmp/fake.strm &

# 读 .strm 探测（应当：参数摘要 sign(hex(16)) / t(unix_ts(10))，判定「可拉流（206 + Range 206）」）
/tmp/pandanexus probe strm --file /tmp/fake.strm

# 对照：不带 Range / 不带 Cookie / 换 UA（看哪些头会影响可用性）
/tmp/pandanexus probe strm --file /tmp/fake.strm --range none
/tmp/pandanexus probe strm --file /tmp/fake.strm --ua "curl/8.0"
# 过期链应 403（把假 CDN 的 --ttl 设 1m 后等一会儿重跑）
```

## 2. M-6：115 直链形态与有效期实测

```bash
# 2.1 只挑少量样本（不要 find 全盘）
ls /opt/media/*.strm 2>/dev/null | head -3
f=$(ls /opt/media/*.strm 2>/dev/null | head -1)

# 2.2 结构：只看参数键名与值形态（工具自动脱敏，不打印原值）
/tmp/pandanexus probe strm --file "$f" --json | tee /tmp/m6-$(date +%s).json

# 2.3 对照实验（同一 URL 换条件，逐条记录）
/tmp/pandanexus probe strm --file "$f" --cookie " "      # 不带 Cookie
/tmp/pandanexus probe strm --file "$f" --ua "Mozilla/5.0 (iPhone; ...)"   # 伪手机 UA
/tmp/pandanexus probe strm --file "$f" --range none      # 无 Range
```

记录表（回填 `br-05` §2.3 与 `docs/todo.md` M-6）：

| 待测项 | 怎么取 | 记录 |
|---|---|---|
| URL 结构与参数键名 | 工具输出的 `参数:` 一行 | |
| 是否含时间戳/签名 | `过期候选键` 与值形态（`unix_ts(10)` / `hex(16)`） | |
| 有效期（1h/24h/7d） | 同一文件隔时段重取链接，旧链用 `probe url` 重测 | |
| 绑定条件（IP/UA/Cookie） | 步骤 2.3 三条对照的状态码 | |
| 失效响应特征 | 失效链的 `status` + `body前缀` + `failure_kind` | |
| 结论分支 | A（无过期/长期有效）或 B（会过期）→ `br-05` §4.2 | |

## 3. V-1：Emby 播放入口探测

```bash
# 3.1 取一个已入库条目的 Emby itemId（用 Emby 网页 URL 里的 itemId 即可）
# 3.2 探测：由 --base + --item 自动构造 /emby/Videos/{id}/stream?static=true
/tmp/pandanexus probe emby \
  --base http://192.168.1.180:8096 \
  --item <itemId> --apikey <EmbyAPIKey> \
  --expect-file "$f" --json | tee /tmp/v1-$(date +%s).json

# 3.3 若真实客户端带的参数更多，直接指定完整请求地址：
/tmp/pandanexus probe emby --play-url 'http://192.168.1.180:8096/emby/Videos/<id>/stream?static=true&MediaSourceId=<ms>&api_key=<k>' --expect-file "$f"
```

判据（全绿才算通过）：

- 首个响应 **302**（不是 200 网页、不是 404/500）
- `Location` 与 `.strm` 原文**一致**（`Location 与 .strm 一致: 一致 ✓`）
- `Location` **不指回 Emby 自身**（否 ✓ = 不是 Emby 中转代理）
- 跟随 Location 后 **206** 且 `Content-Type` 是媒体（非 `text/html`）
- 之后用真实客户端（局域网 + 蜂窝各一次）起播、拖动验证一次

不通过时：按 `br-05` §11 处理——**记录证据后回到播放方案评审，不得私改中枢代理播放**。

## 4. 收尾

- 把 `--json` 结果（已脱敏：query 值只剩 `<长度>`）归档到演练记录，不要把**原始完整直链**写进文档/仓库
- 回填 `br-05` §2.3 / §4.2 结论与 `docs/todo.md` 的 M-6 / V-1
- 结论若为分支 B（会过期），按 `br-05` §4.2 启用续期默认值并安排 7 天观察

## 5. 红线

- 一次只测 1–2 条链，间隔随机；失败退避；不批量、不并发
- 只读，不做转存/删除/改目录
- 不要把 `.strm` 的完整 URL 贴到聊天、issue、文档里（视同凭据，BR-R5）
