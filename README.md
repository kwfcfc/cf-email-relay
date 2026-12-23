# cf-email-relay

**中文** | [English](README.en.md)

让不开放 25 端口的自建 [Stalwart](https://stalw.art) 也能收信。

MX 指向 Cloudflare Email Routing，Email Worker 在 SMTP 会话中决定是否接收，把邮件放进 Cloudflare Queue；
和 Stalwart 部署在一起的 Go relay 通过 HTTPS 拉取队列，落盘后用 SMTP 或 LMTP 投递给 Stalwart 的内网监听。
relay 不需要任何入站端口。

本项目只负责收信，不是 POP/IMAP 客户端，也不是发信中继。

```
发件方 MTA ──SMTP──▶ Cloudflare Email Routing (MX)
                          │
                          ▼
                 Email Worker：规则、配额、大小检查
                          │  小邮件：原文放在队列消息里
                          │  大邮件：原文写入 KV，队列消息只带信封
                          ▼
                 Cloudflare Queue（HTTP pull）
                          │
   ┌──────────── 你的主机，无入站端口 ─────────────┐
   │  cf-email-relay                               │
   │    拉取 → 本地 spool → ack → SMTP/LMTP 投递   │
   │    同步收件人规则到 KV，定时写心跳             │
   │                     │                         │
   │                     ▼                         │
   │                 Stalwart                      │
   └───────────────────────────────────────────────┘
```

## 部署

### 1. Cloudflare

```sh
cd worker
wrangler kv namespace create MAIL_KV     # 把 id 填进 wrangler.jsonc
wrangler queues create cf-email-relay
wrangler queues consumer http add cf-email-relay --message-retries 5 --visibility-timeout-secs 300
wrangler deploy
wrangler queues info cf-email-relay      # 记下 Queue ID
```

- 在 Email Routing 中为域名启用路由（MX 改为指向 Cloudflare），把 Catch-all 或具体地址设为 *Send to a Worker → cf-email-relay*。
- 创建 API Token，权限为 **Account › Queues › Edit** 和 **Account › Workers KV Storage › Edit**。

### 2. Stalwart

给 relay 单独建一个不对外发布的 SMTP（或 LMTP）监听：

```json
{ "name": "cf-relay", "bind": {"127.0.0.1:2525": true}, "protocol": "smtp", "useTls": false }
```

在 Docker 中可以绑定 `0.0.0.0:2525`，但不要在 `ports:` 里发布它。

Stalwart 默认要求 25 以外的端口先认证（`MtaStageAuth.require` 为 `local_port != 25`），需要为这个监听豁免：

```json
{ "require": { "match": { "0": { "if": "listener == 'cf-relay'", "then": "false" } }, "else": "local_port != 25" } }
```

未认证的会话不能转发到外部域名，并且照常经过垃圾过滤。
`MtaStageData` 中的 `Return-Path`、`Received`、`Authentication-Results` 等头默认只在 25 端口添加，
可以把条件改为 `local_port == 25 || listener == 'cf-relay'`。

SenderAuth 默认只在 `local_port == 25` 时检查 SPF、DMARC 和反向解析，DKIM 总会验证，
所以 relay 的内网 IP 不会导致 SPF 误判。Cloudflare 本身只转发 SPF 或 DKIM 至少一项通过的邮件。

如果要自动同步收件人，给 relay 一个只读的管理账号或 API token，权限为
`sysDomainGet`、`sysDomainQuery`、`sysAccountGet`、`sysAccountQuery`、`sysMailingListGet`、`sysMailingListQuery`，
可选 `sysMaskedEmailGet`、`sysMaskedEmailQuery`。

### 3. relay

```sh
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(git describe --always)" \
  -o cf-email-relay ./cmd/cf-email-relay
cp deploy/relay.env.example deploy/relay.env    # 按注释填写
./cf-email-relay --env-file deploy/relay.env check
./cf-email-relay --env-file deploy/relay.env run
```

全部配置项见 `deploy/relay.env.example`，密钥都可以改用 `*_FILE` 从文件读取。

- systemd：`deploy/cf-email-relay.service`
- Docker：`Dockerfile` 基于 distroless，以 nonroot 运行，spool 在卷 `/var/lib/cf-email-relay` 上，自带 `HEALTHCHECK`。
  和 Stalwart 一起编排的示例见 `deploy/compose.example.yaml`。

## 收件人规则

Worker 从 KV 键 `rules` 读取规则，格式见 `deploy/rules.example.json`：

| 字段 | 含义 |
|---|---|
| `recipients` | 接收的地址，大小写不敏感 |
| `domains` | 托管的域名；`catch_all: true` 接收任意本地部分，`subaddressing: false` 关闭 `+tag` |
| `subaddress_separator` | 子地址分隔符，默认 `"+"`，可写多个字符，`""` 表示关闭 |
| `deny_senders` | `user@x` 精确匹配，`@x` 匹配该域名及其子域名 |
| `deny_recipients` | 存在但不接收外部来信的地址 |

更新规则有三种方式：

- **自动同步**：设置 `RELAY_STALWART_URL` 和/或 `RELAY_RULES_FILE` 后，relay 每隔 `RELAY_RULES_SYNC_INTERVAL` 生成一次规则，和 KV 中的不同时才写入；生成结果一个地址都不收时不会写入。
  从 Stalwart 同步的内容包括账号和邮件列表的地址与别名、域名别名、catch-all 域名和关闭子地址的域名。
  开启同步后 relay 会覆盖 `rules` 键，手写的规则请放进 `RELAY_RULES_FILE`，它会合并在 Stalwart 的结果之上。
- **用 relay 手动推送**：`cf-email-relay rules build`（只打印）、`rules push [--force]`、`rules show`。
- **直接写 KV**：`wrangler kv key put --binding MAIL_KV rules "$(cat rules.json)" --remote`。

Worker 读 KV 时有 `KV_CACHE_TTL` 秒（默认 60）的边缘缓存，规则变更最多延迟这么久生效。

## 运维

```sh
cf-email-relay check                            # 检查 token、队列、KV、SMTP 和规则来源
cf-email-relay spool list [--failed] [--json]   # 待投递 / 已失败的邮件
cf-email-relay spool retry ID... | --all        # 把失败的邮件放回队列
cf-email-relay health                           # 供 Docker HEALTHCHECK 和监控使用
```

Worker 为每封邮件输出一行 JSON 日志（`outcome`、`why`、当日用量 `usage`），可在 Workers Logs 中查看。

下线 relay 时，删除心跳键（`wrangler kv key delete --binding MAIL_KV relay:heartbeat --remote`）
或把 `RELAY_STALE_SECONDS` 设为 `"0"`，否则心跳过期后 Worker 会一直让发件方稍后重试。

## 默认上限

默认值按 Workers 免费版设计，可在 `worker/wrangler.jsonc` 的 `vars` 中修改，`"0"` 表示不限制。
日计数在 00:00 UTC 重置，和 Cloudflare 免费额度一致。

| 免费额度 | 每封邮件的消耗 | 默认上限 |
|---|---|---|
| Queues：10,000 次操作/天，每 64 KB 计一次 | 写、读、ack 共 3 次 | `DAILY_MESSAGE_LIMIT=1000` |
| KV 写：1,000 次/天 | 大邮件 1 次；另有每小时 1 次心跳、规则变化时 1 次 | `DAILY_KV_LIMIT=500` |
| KV 存储：1 GB | 大邮件在被 relay 取走前占用空间 | `MAX_MESSAGE_BYTES=10 MiB`、`DAILY_KV_BYTES_LIMIT=400 MiB`、`KV_TTL_SECONDS=2 天` |
| KV 读：100,000 次/天 | 2 次（规则和心跳） | — |
| Durable Objects：100,000 次请求/天、100,000 行写入/天 | 1 次请求（因超限被 defer 的重投也算）；放行时写入几行 | 无单独上限；额度用完时 Worker 返回 4xx |
| Queue 消息保留 24 小时 | — | relay 落盘后立即 ack；心跳超过 `RELAY_STALE_SECONDS=6h` 时 Worker 让发件方稍后重试 |

`HOURLY_MESSAGE_LIMIT=300` 和 `SENDER_HOURLY_LIMIT=60`（按发件域名）防止突发流量一次耗尽当天的额度。
队列为空时，relay 的轮询间隔从 5 秒逐步退避到 30 秒。实测返回空结果的拉取不计入 Queue 的计费操作。

## 失败处理

**Worker**：在 SMTP 会话中决定，发件方立即得到结果。

| 情况 | 结果 |
|---|---|
| 收件人不存在、域名未托管、收件人或发件人被禁止 | 5xx 拒收 |
| 超过 `MAX_MESSAGE_BYTES` | 5xx 拒收 |
| KV 中没有有效规则 | 按 `MISSING_RULES_ACTION`，默认 defer |
| relay 心跳过期 | 按 `RELAY_STALE_ACTION`，默认 defer |
| 超出配额 | 按 `OVER_LIMIT_ACTION`，默认 defer |
| 读取 KV 或配额计数出错 | defer |
| 写入 KV 或 Queue 出错 | 设置了 `FALLBACK_FORWARD_TO` 时转发，否则 defer |

defer 会返回临时 4xx，发件方 MTA 通常会持续重试数天。
`forward` 要求 `FALLBACK_FORWARD_TO` 是 Email Routing 中已验证的目标地址，否则按 defer 处理。

**relay**：邮件已被 Cloudflare 接收之后。

| 情况 | 处理 |
|---|---|
| Stalwart 不可达或返回 4xx | 留在 spool 中按指数退避重试（1 分钟起，最长间隔 1 小时）；超过 `RELAY_DELIVERY_MAX_AGE`（默认 5 天）后移入 `failed/` |
| Stalwart 返回 5xx | 移入 `failed/`，并立即同步一次规则 |
| spool 达到 `RELAY_SPOOL_MAX_*` | 暂停拉取，邮件留在队列中；暂停期间不写心跳 |
| 大邮件在 KV 中暂时读不到 | 60 秒后重投，3 次后放弃并记录 |
| 无法解析的队列消息 | 保存为 `failed/poison-*.bin` 后 ack |
| 同一封邮件被重复投递 | 按信封 ID 和（Message-ID，收件人）去重 |

## 已知限制

- relay 遇到永久失败时不生成退信，邮件只会进入 `failed/`。Worker 已经提前拒收了不存在的收件人，所以这只会发生在两次规则同步之间。
- Cloudflare 对一次多收件人的 SMTP 事务只回复一个结果：只要有一个收件人被拒，发件方就可能认为整封失败，而其他收件人已经入队。
- Stalwart 看到的连接来源是 relay，基于来源 IP 的检查（DNSBL、iprev）不再有效；DKIM 和内容过滤不受影响。

## 开发

```sh
go test -race ./...

cd worker
wrangler types                  # 生成 worker-configuration.d.ts
tsc -p .
node --test test/*.test.ts      # 需要 Node.js 22.18 以上
```

`nix develop ./nix` 提供 Go 和 wrangler。

在本地模拟收信：

```sh
cd worker
wrangler kv key put --binding MAIL_KV rules '{"version":1,"recipients":["alice@example.com"]}' --local
wrangler dev --local
curl -X POST 'http://127.0.0.1:8787/cdn-cgi/handler/email?from=bob@x.test&to=alice%2Btag@example.com' --data-binary @mail.eml
```

## 参考

- Email Worker `email()` 处理函数：https://developers.cloudflare.com/email-service/api/route-emails/email-handler/
- Queues pull consumer：https://developers.cloudflare.com/queues/configuration/pull-consumers/
- Stalwart NetworkListener：https://stalw.art/docs/ref/object/network-listener/
- Stalwart SenderAuth：https://stalw.art/docs/ref/object/sender-auth/

## 许可证

[MIT + NO CLAUDE License (`MITNC-1.0`)](https://github.com/the-shop/mitnc)，SPDX 标识为 `LicenseRef-MITNC-1.0`，见 [`LICENSE`](LICENSE)。

注意：这是一个 **source-available**（源代码可用）协议，并非完全符合 OSI 开源定义的协议——它向除 Anthropic, PBC 及其关联方等被排除方以外的所有人授予类 MIT 权限。
