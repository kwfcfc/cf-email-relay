import { encodeEnvelope, kvKeyFor, type EnvelopeHeader } from "./envelope";
import { QuotaCounter } from "./quota";
import { checkRecipient, checkSender, compileRules, splitAddress, type CompiledRules } from "./rules";
import { loadSettings, type Settings, type SoftAction } from "./settings";

export { QuotaCounter };

// Throwing from the handler makes Email Routing answer with a temporary 4xx,
// so the sender retries later.
class DeferError extends Error {
  override name = "DeferError";
}

type Log = (outcome: string, detail?: Record<string, unknown>) => void;

let rulesCache: { text: string; compiled: CompiledRules } | null = null;

function compileCached(text: string): CompiledRules {
  if (rulesCache && rulesCache.text === text) return rulesCache.compiled;
  const compiled = compileRules(JSON.parse(text));
  rulesCache = { text, compiled };
  return compiled;
}

function parseHeartbeat(text: string | null): number | null {
  if (text === null) return null;
  try {
    const v: unknown = JSON.parse(text);
    if (typeof v === "number") return v;
    if (v && typeof v === "object" && typeof (v as { at?: unknown }).at === "number") {
      return (v as { at: number }).at;
    }
  } catch {
    // fall through
  }
  return null;
}

/**
 * Returns true only for "accept". Otherwise the message is rejected or
 * forwarded, or DeferError is thrown.
 */
async function applyAction(
  message: ForwardableEmailMessage,
  s: Settings,
  log: Log,
  action: SoftAction,
  why: string,
  reason: string,
  detail: Record<string, unknown> = {},
): Promise<boolean> {
  switch (action) {
    case "accept":
      log("policy_accept", { why, ...detail });
      return true;
    case "reject":
      message.setReject(reason);
      log("rejected", { why, ...detail });
      return false;
    case "forward":
      if (s.fallbackForwardTo !== "" && message.canBeForwarded) {
        await message.forward(s.fallbackForwardTo, new Headers({ "X-CF-Email-Relay": why }));
        log("forwarded", { why, ...detail });
        return false;
      }
      break; // no usable fallback: defer instead
    case "defer":
      break;
  }
  log("deferred", { why, ...detail });
  throw new DeferError(reason);
}

async function handleEmail(message: ForwardableEmailMessage, env: Env, ctx: ExecutionContext): Promise<void> {
  const { settings: s, warnings } = loadSettings(env as unknown as Record<string, unknown>);
  const id = crypto.randomUUID();
  const base = { id, from: message.from, to: message.to, size: message.rawSize };
  const log: Log = (outcome, detail = {}) => console.log(JSON.stringify({ outcome, ...base, ...detail }));
  for (const w of warnings) console.warn(JSON.stringify({ warning: w }));

  if (message.to.length > 512 || message.from.length > 512 || splitAddress(message.to) === null) {
    message.setReject("5.1.3 Bad address syntax");
    log("rejected", { why: "invalid_envelope" });
    return;
  }
  if (message.rawSize > s.maxMessageBytes) {
    message.setReject("5.3.4 Message size exceeds fixed maximum message size");
    log("rejected", { why: "too_big", limit: s.maxMessageBytes });
    return;
  }

  let rulesText: string | null;
  let heartbeatText: string | null;
  try {
    [rulesText, heartbeatText] = await Promise.all([
      env.MAIL_KV.get(s.rulesKey, { cacheTtl: s.kvCacheTtl }),
      s.relayStaleSeconds > 0 ? env.MAIL_KV.get(s.heartbeatKey, { cacheTtl: s.kvCacheTtl }) : Promise.resolve(null),
    ]);
  } catch (err) {
    log("deferred", { why: "kv_read_failed", error: String(err) });
    throw new DeferError("4.3.0 Temporary lookup failure, try again later");
  }

  let rules: CompiledRules | null = null;
  if (rulesText !== null) {
    try {
      rules = compileCached(rulesText);
    } catch (err) {
      console.error(JSON.stringify({ error: `invalid rules document: ${String(err)}`, key: s.rulesKey }));
    }
  }

  if (rules === null) {
    const go = await applyAction(message, s, log, s.missingRulesAction, "rules_missing",
      "4.3.0 Recipient rules not available, try again later");
    if (!go) return;
  } else {
    for (const verdict of [checkSender(rules, message.from), checkRecipient(rules, message.to)]) {
      if (!verdict.ok) {
        message.setReject(verdict.reason);
        log("rejected", { why: verdict.code, rules: rules.generatedAt });
        return;
      }
    }
  }

  const heartbeatAt = parseHeartbeat(heartbeatText);
  if (heartbeatAt !== null && s.relayStaleSeconds > 0) {
    const age = Math.floor(Date.now() / 1000) - heartbeatAt;
    if (age > s.relayStaleSeconds) {
      const go = await applyAction(message, s, log, s.relayStaleAction, "relay_stale",
        "4.3.2 Mail system temporarily unavailable, try again later", { heartbeat_age: age });
      if (!go) return;
    }
  }

  const willSpill = message.rawSize > s.inlineMaxBytes;
  let admit;
  try {
    admit = await env.QUOTA.get(env.QUOTA.idFromName("global")).admit({
      now: Date.now(),
      bytes: message.rawSize,
      kv: willSpill,
      senderDomain: splitAddress(message.from)?.domain ?? "<>",
      limits: {
        dailyMessages: s.dailyMessageLimit,
        hourlyMessages: s.hourlyMessageLimit,
        senderHourly: s.senderHourlyLimit,
        dailyKv: s.dailyKvLimit,
        dailyKvBytes: s.dailyKvBytesLimit,
      },
    });
  } catch (err) {
    log("deferred", { why: "quota_unavailable", error: String(err) });
    throw new DeferError("4.3.0 Temporary failure, try again later");
  }
  if (!admit.ok) {
    await applyAction(message, s, log, s.overLimitAction, "over_limit",
      "4.7.0 Too many messages, try again later", { limit: admit.limit, usage: admit.usage });
    return;
  }

  let kvKey: string | undefined;
  try {
    const raw = new Uint8Array(await new Response(message.raw).arrayBuffer());
    const storage = raw.byteLength > s.inlineMaxBytes ? "kv" : "inline";
    const header: EnvelopeHeader = {
      v: 1,
      id,
      from: message.from,
      to: message.to,
      size: raw.byteLength,
      received_at: Date.now(),
      storage,
    };
    const messageId = message.headers.get("message-id")?.trim();
    if (messageId) header.message_id = messageId.slice(0, 998);
    if (storage === "kv") {
      kvKey = kvKeyFor(id);
      header.kv_key = kvKey;
      await env.MAIL_KV.put(kvKey, raw, { expirationTtl: s.kvTtlSeconds });
    }
    await env.MAIL_QUEUE.send(encodeEnvelope(header, raw), { contentType: "bytes" });
    log("accepted", { storage, usage: admit.usage });
  } catch (err) {
    console.error(JSON.stringify({ error: String(err), stage: "store", ...base }));
    if (kvKey) ctx.waitUntil(env.MAIL_KV.delete(kvKey).catch(() => undefined));
    if (s.fallbackForwardTo !== "" && message.canBeForwarded) {
      try {
        await message.forward(s.fallbackForwardTo, new Headers({ "X-CF-Email-Relay": "store_failed" }));
        log("forwarded", { why: "store_failed" });
        return;
      } catch (fwdErr) {
        console.error(JSON.stringify({ error: String(fwdErr), stage: "fallback_forward", ...base }));
      }
    }
    log("deferred", { why: "store_failed" });
    throw new DeferError("4.3.0 Temporary storage failure, try again later");
  }
}

export default {
  email: handleEmail,
} satisfies ExportedHandler<Env>;
