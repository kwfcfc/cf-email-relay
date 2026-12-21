# cf-email-relay

[中文](README.md) | **English**

Receive inbound email on a self-hosted [Stalwart](https://stalw.art) server without opening port 25.

MX records point to Cloudflare Email Routing. An Email Worker decides during the SMTP session whether to accept each message and places it into a Cloudflare Queue. A Go relay deployed alongside Stalwart pulls from the queue over HTTPS, spools messages to disk, and delivers them to Stalwart's internal listener over SMTP or LMTP. The relay requires no inbound ports.

This project handles inbound email only; it is not a POP/IMAP client or an outbound relay.

```
Sender MTA ──SMTP──▶ Cloudflare Email Routing (MX)
                          │
                          ▼
                 Email Worker: rules, quotas, size checks
                          │  Small mail: raw message in queue payload
                          │  Large mail: raw message in KV, envelope only in queue
                          ▼
                 Cloudflare Queue (HTTP pull)
                          │
   ┌────────── Your host, no inbound ports ──────────┐
   │  cf-email-relay                                 │
   │    pull → local spool → ack → SMTP/LMTP deliver │
   │    sync recipient rules to KV, send heartbeats  │
   │                       │                         │
   │                       ▼                         │
   │                   Stalwart                      │
   └─────────────────────────────────────────────────┘
```

## Deployment

### 1. Cloudflare

```sh
cd worker
wrangler kv namespace create MAIL_KV     # put the id into wrangler.jsonc
wrangler queues create cf-email-relay
wrangler queues consumer http add cf-email-relay --message-retries 5 --visibility-timeout-secs 300
wrangler deploy
wrangler queues info cf-email-relay      # note the Queue ID
```

- Enable Email Routing for your domain (update MX records to point to Cloudflare), and configure Catch-all or specific addresses to *Send to a Worker → cf-email-relay*.
- Create an API Token with **Account › Queues › Edit** and **Account › Workers KV Storage › Edit** permissions.

### 2. Stalwart

Create a dedicated, unexposed SMTP (or LMTP) listener for the relay:

```json
{ "name": "cf-relay", "bind": {"127.0.0.1:2525": true}, "protocol": "smtp", "useTls": false }
```

In Docker you may bind to `0.0.0.0:2525`, but do not publish it in `ports:`.

By default, Stalwart requires authentication on ports other than 25 (`MtaStageAuth.require` is `local_port != 25`). Exempt this listener:

```json
{ "require": { "match": { "0": { "if": "listener == 'cf-relay'", "then": "false" } }, "else": "local_port != 25" } }
```

Unauthenticated sessions cannot relay to external domains and still pass through spam filtering.
Headers in `MtaStageData` such as `Return-Path`, `Received`, and `Authentication-Results` are only added on port 25 by default; you can update the condition to `local_port == 25 || listener == 'cf-relay'`.

SenderAuth only checks SPF, DMARC, and reverse DNS on `local_port == 25` by default, while DKIM is always verified, so the relay's internal IP will not cause false SPF failures. Cloudflare itself only forwards messages that pass at least one of SPF or DKIM.

To automatically sync recipients, give the relay a read-only admin account or API token with `sysDomainGet`, `sysDomainQuery`, `sysAccountGet`, `sysAccountQuery`, `sysMailingListGet`, `sysMailingListQuery`, and optionally `sysMaskedEmailGet`, `sysMaskedEmailQuery`.

### 3. relay

```sh
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(git describe --always)" \
  -o cf-email-relay ./cmd/cf-email-relay
cp deploy/relay.env.example deploy/relay.env    # fill in as commented
./cf-email-relay --env-file deploy/relay.env check
./cf-email-relay --env-file deploy/relay.env run
```

See `deploy/relay.env.example` for all configuration options. Any secret can be read from a file via `*_FILE`.

- systemd: `deploy/cf-email-relay.service`
- Docker: `Dockerfile` is based on distroless, runs as `nonroot`, stores the spool on `/var/lib/cf-email-relay`, and includes a `HEALTHCHECK`.
  See `deploy/compose.example.yaml` for an example Compose setup alongside Stalwart.

## Recipient Rules

The Worker reads rules from the KV key `rules` (format in `deploy/rules.example.json`):

| Field | Meaning |
|---|---|
| `recipients` | Accepted addresses (case-insensitive) |
| `domains` | Hosted domains; `catch_all: true` accepts any local part, `subaddressing: false` disables `+tag` |
| `subaddress_separator` | Subaddress separator, defaults to `"+"`; may contain multiple characters, `""` disables it |
| `deny_senders` | `user@x` matches exactly; `@x` matches the domain and its subdomains |
| `deny_recipients` | Existing addresses that do not accept external mail |

There are three ways to update rules:

- **Automatic sync**: With `RELAY_STALWART_URL` and/or `RELAY_RULES_FILE` configured, the relay generates rules every `RELAY_RULES_SYNC_INTERVAL` and writes to KV only when they differ from what is stored. If the generated ruleset accepts zero addresses, it refuses to write.
  Synced data from Stalwart includes account and mailing-list addresses and aliases, domain aliases, catch-all domains, and domains with subaddressing disabled.
  When sync is enabled, the relay overwrites the `rules` key; put manual rules in `RELAY_RULES_FILE`, which is merged on top of Stalwart's output.
- **Manual push via relay**: `cf-email-relay rules build` (print only), `rules push [--force]`, `rules show`.
- **Direct KV write**: `wrangler kv key put --binding MAIL_KV rules "$(cat rules.json)" --remote`.

The Worker caches KV reads at the edge for `KV_CACHE_TTL` seconds (default 60), so rule changes may take up to that long to take effect.

## Operations

```sh
cf-email-relay check                            # check token, queue, KV, SMTP, and rule sources
cf-email-relay spool list [--failed] [--json]   # pending / failed messages
cf-email-relay spool retry ID... | --all        # requeue failed messages
cf-email-relay health                           # for Docker HEALTHCHECK and monitoring
```

The Worker emits one JSON log line per message (`outcome`, `why`, daily `usage`), viewable in Workers Logs.

When decommissioning the relay, delete the heartbeat key (`wrangler kv key delete --binding MAIL_KV relay:heartbeat --remote`) or set `RELAY_STALE_SECONDS` to `"0"`. Otherwise, once the heartbeat expires, the Worker will keep telling senders to retry later.

## Default Limits

Defaults are sized for the Workers free tier and can be changed under `vars` in `worker/wrangler.jsonc` (`"0"` disables a limit). Daily counters reset at 00:00 UTC to match Cloudflare's free quotas.

| Free Quota | Cost per Message | Default Limit |
|---|---|---|
| Queues: 10,000 ops/day, billed per 64 KB | 3 ops (write, read, ack) | `DAILY_MESSAGE_LIMIT=1000` |
| KV writes: 1,000/day | 1 for large mail; plus 1 heartbeat/hour and 1 on rule changes | `DAILY_KV_LIMIT=500` |
| KV storage: 1 GB | Used by large mail until pulled by the relay | `MAX_MESSAGE_BYTES=10 MiB`, `DAILY_KV_BYTES_LIMIT=400 MiB`, `KV_TTL_SECONDS=2 days` |
| KV reads: 100,000/day | 2 reads (rules and heartbeat) | — |
| Durable Objects: 100,000 requests/day, 100,000 row writes/day | 1 request (including retries deferred due to limits); a few row writes when accepted | No separate limit; the Worker returns 4xx if exhausted |
| Queue retention: 24 hours | — | The relay acks immediately after spooling; when the heartbeat exceeds `RELAY_STALE_SECONDS=6h`, the Worker defers senders |

`HOURLY_MESSAGE_LIMIT=300` and `SENDER_HOURLY_LIMIT=60` (per sender domain) prevent traffic spikes from exhausting the entire daily quota at once.
When the queue is empty, the relay backs off its polling interval from 5 seconds up to 30 seconds. In practice, empty pulls do not count as billable Queue operations.

## Failure Handling

**Worker**: decided during the SMTP session; the sender receives the result immediately.

| Condition | Result |
|---|---|
| Unknown recipient, unhosted domain, denied recipient or sender | 5xx reject |
| Exceeds `MAX_MESSAGE_BYTES` | 5xx reject |
| No valid rules in KV | Per `MISSING_RULES_ACTION` (default: defer) |
| Stale relay heartbeat | Per `RELAY_STALE_ACTION` (default: defer) |
| Quota exceeded | Per `OVER_LIMIT_ACTION` (default: defer) |
| Error reading KV or quota counters | defer |
| Error writing KV or Queue | Forward if `FALLBACK_FORWARD_TO` is set; otherwise defer |

`defer` returns a temporary 4xx, so sender MTAs typically retry for several days.
`forward` requires `FALLBACK_FORWARD_TO` to be a verified destination address in Email Routing; otherwise it falls back to `defer`.

**relay**: after Cloudflare has accepted the message.

| Condition | Handling |
|---|---|
| Stalwart unreachable or returns 4xx | Kept in spool and retried with exponential backoff (starting at 1 minute, max interval 1 hour); moved to `failed/` after `RELAY_DELIVERY_MAX_AGE` (default: 5 days) |
| Stalwart returns 5xx | Moved to `failed/`, and triggers an immediate rules sync |
| Spool reaches `RELAY_SPOOL_MAX_*` | Pauses pulling, leaving messages in the queue; heartbeats are skipped while paused |
| Large mail temporarily missing from KV | Retried after 60 seconds; dropped and logged after 3 attempts |
| Unparseable queue message | Saved as `failed/poison-*.bin` and acked |
| Duplicate delivery of the same message | Deduplicated by envelope ID and `(Message-ID, recipient)` |

## Known Limitations

- The relay does not generate bounces on permanent failures; messages are simply moved to `failed/`. Because the Worker already rejects nonexistent recipients up front, this only occurs between rule syncs.
- Cloudflare returns a single result for a multi-recipient SMTP transaction: if any one recipient is rejected, the sender may consider the entire message failed while other recipients have already been queued.
- Stalwart sees the relay as the connection source, so source-IP checks (DNSBL, iprev) no longer work. DKIM and content filtering are unaffected.

## Development

```sh
go test -race ./...

cd worker
wrangler types                  # generate worker-configuration.d.ts
tsc -p .
node --test test/*.test.ts      # requires Node.js 22.18+
```

`nix develop ./nix` provides Go and `wrangler`.

Simulate inbound email locally:

```sh
cd worker
wrangler kv key put --binding MAIL_KV rules '{"version":1,"recipients":["alice@example.com"]}' --local
wrangler dev --local
curl -X POST 'http://127.0.0.1:8787/cdn-cgi/handler/email?from=bob@x.test&to=alice%2Btag@example.com' --data-binary @mail.eml
```

## References

- Email Worker `email()` handler: https://developers.cloudflare.com/email-service/api/route-emails/email-handler/
- Queues pull consumer: https://developers.cloudflare.com/queues/configuration/pull-consumers/
- Stalwart NetworkListener: https://stalw.art/docs/ref/object/network-listener/
- Stalwart SenderAuth: https://stalw.art/docs/ref/object/sender-auth/

## License

[MIT + NO CLAUDE License (`MITNC-1.0`)](https://github.com/the-shop/mitnc) (SPDX identifier: `LicenseRef-MITNC-1.0`) — see [`LICENSE`](LICENSE).

Note: this is a **source-available** license, not strictly OSI-approved open source — it grants MIT-style permissions to everyone except Excluded Parties such as Anthropic, PBC and its affiliates.
