# BR-5 待办 #5：X-Forwarded-Host 可信代理白名单

## 问题

`internal/server/emby_play.go` 的 `parseForwardedHost` 原本无条件信任 `X-Forwarded-Host` /
`X-Forwarded-Proto`（只做字符集限制）。显式配置 `playback.base_url` 时，任意客户端都能构造
任意 host 的 302 `Location`（开放重定向/伪造内网地址）。

## 口径

- 新增配置 `playback.trusted_proxies`（`[]string`，CIDR 或单个 IP，支持 IPv4/IPv6 与逗号分隔多值；
  非法项在 `Config.Validate` 阶段报错，启动即失败）。
- 默认值：`["127.0.0.1/32", "::1/128"]`（仅本机回环，兼容同机反代）；显式写 `[]` 表示不信任任何代理。
- **信任判定只看直连对端 `RemoteAddr`**：命中白名单才采信 `X-Forwarded-Host` /
  `X-Forwarded-Proto`；未命中则忽略转发头，按 `r.Host` → 配置兜底派生。
- **多跳代理链**：不依据 `X-Forwarded-For` 左侧任意值提升信任（左侧可被客户端伪造）。
  `forwardedClientIP` 仅在 `RemoteAddr` 可信时，从右往左跳过白名单内的代理跳定位真实客户端；
  该结果只用于观测语义，不参与转发头信任判定。
- 非法白名单配置在请求处理路径上按 fail closed 处理（视为不可信）。
- `gateway` 反代中枢前会重建转发头：入站对端不可信时用 `r.Host` + 实际入站协议覆盖
  `X-Forwarded-Host` / `X-Forwarded-Proto`，并丢弃客户端自带的 `X-Forwarded-For`；
  避免中枢因「来源=回环网关」而误采信客户端伪造头。

## xibei16g 部署建议

线上拓扑：`公网入口 → pandanexus-gateway(0.0.0.0:8080) → 中枢(127.0.0.1:8081)`。
实测 gateway 到中枢的连接来源为 `127.0.0.1`；公网/LAN 到 gateway 的来源不是回环。
因此 `config.yaml` 的 `playback` 段显式写：

```yaml
playback:
  trusted_proxies: ["127.0.0.1/32", "::1/128"]
```

与默认值一致；若省略该项也按默认回环白名单生效。若未来前置反代改为非回环地址，把其实际
IP/CIDR 加入白名单；若完全不需要转发头（只靠 `r.Host`），可显式写 `[]`。
