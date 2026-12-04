export type Action = "defer" | "reject" | "forward";
export type SoftAction = Action | "accept";

export interface Settings {
  maxMessageBytes: number;
  inlineMaxBytes: number;
  kvTtlSeconds: number;
  dailyMessageLimit: number;
  hourlyMessageLimit: number;
  senderHourlyLimit: number;
  dailyKvLimit: number;
  dailyKvBytesLimit: number;
  overLimitAction: Action;
  missingRulesAction: SoftAction;
  relayStaleSeconds: number;
  relayStaleAction: SoftAction;
  fallbackForwardTo: string;
  rulesKey: string;
  heartbeatKey: string;
  kvCacheTtl: number;
}

const EMAIL_ROUTING_MAX_BYTES = 25 * 1024 * 1024;
// Leaves room for metadata and the envelope header below the 128,000-byte
// queue message limit.
const QUEUE_INLINE_CEILING = 120_000;
const KV_MIN_TTL = 60;
const KV_MIN_CACHE_TTL = 30;

// Sized for the Workers Free plan.
export const DEFAULTS = {
  MAX_MESSAGE_BYTES: 10 * 1024 * 1024,
  // With the header, fits one 64 KB queue billing unit.
  INLINE_MAX_BYTES: 60_000,
  // Outlives the 24h free-plan queue retention.
  KV_TTL_SECONDS: 2 * 24 * 3600,
  DAILY_MESSAGE_LIMIT: 1000,
  HOURLY_MESSAGE_LIMIT: 300,
  SENDER_HOURLY_LIMIT: 60,
  DAILY_KV_LIMIT: 500,
  DAILY_KV_BYTES_LIMIT: 400 * 1024 * 1024,
  RELAY_STALE_SECONDS: 6 * 3600,
  KV_CACHE_TTL: 60,
} as const;

type VarBag = Record<string, unknown>;

function int(env: VarBag, name: keyof typeof DEFAULTS, warnings: string[]): number {
  const raw = env[name];
  if (raw === undefined || raw === null || raw === "") return DEFAULTS[name];
  const n = typeof raw === "number" ? raw : Number(String(raw).trim());
  if (!Number.isFinite(n) || n < 0 || !Number.isInteger(n)) {
    warnings.push(`${name}=${String(raw)} is not a non-negative integer; using ${DEFAULTS[name]}`);
    return DEFAULTS[name];
  }
  return n;
}

function str(env: VarBag, name: string, fallback: string): string {
  const raw = env[name];
  if (typeof raw !== "string") return fallback;
  const v = raw.trim();
  return v === "" ? fallback : v;
}

function action<T extends string>(
  env: VarBag,
  name: string,
  allowed: readonly T[],
  fallback: T,
  warnings: string[],
): T {
  const v = str(env, name, fallback).toLowerCase();
  if ((allowed as readonly string[]).includes(v)) return v as T;
  warnings.push(`${name}=${v} is not one of ${allowed.join("|")}; using ${fallback}`);
  return fallback;
}

export function loadSettings(env: VarBag): { settings: Settings; warnings: string[] } {
  const warnings: string[] = [];
  const hard: Action[] = ["defer", "reject", "forward"];
  const soft: SoftAction[] = ["defer", "reject", "forward", "accept"];

  let maxMessageBytes = int(env, "MAX_MESSAGE_BYTES", warnings);
  if (maxMessageBytes === 0 || maxMessageBytes > EMAIL_ROUTING_MAX_BYTES) maxMessageBytes = EMAIL_ROUTING_MAX_BYTES;

  let inlineMaxBytes = int(env, "INLINE_MAX_BYTES", warnings);
  if (inlineMaxBytes > QUEUE_INLINE_CEILING) {
    warnings.push(`INLINE_MAX_BYTES clamped to ${QUEUE_INLINE_CEILING} (queue message limit)`);
    inlineMaxBytes = QUEUE_INLINE_CEILING;
  }

  const settings: Settings = {
    maxMessageBytes,
    inlineMaxBytes,
    kvTtlSeconds: Math.max(KV_MIN_TTL, int(env, "KV_TTL_SECONDS", warnings)),
    dailyMessageLimit: int(env, "DAILY_MESSAGE_LIMIT", warnings),
    hourlyMessageLimit: int(env, "HOURLY_MESSAGE_LIMIT", warnings),
    senderHourlyLimit: int(env, "SENDER_HOURLY_LIMIT", warnings),
    dailyKvLimit: int(env, "DAILY_KV_LIMIT", warnings),
    dailyKvBytesLimit: int(env, "DAILY_KV_BYTES_LIMIT", warnings),
    overLimitAction: action(env, "OVER_LIMIT_ACTION", hard, "defer", warnings),
    missingRulesAction: action(env, "MISSING_RULES_ACTION", soft, "defer", warnings),
    relayStaleSeconds: int(env, "RELAY_STALE_SECONDS", warnings),
    relayStaleAction: action(env, "RELAY_STALE_ACTION", soft, "defer", warnings),
    fallbackForwardTo: str(env, "FALLBACK_FORWARD_TO", ""),
    rulesKey: str(env, "RULES_KV_KEY", "rules"),
    heartbeatKey: str(env, "HEARTBEAT_KV_KEY", "relay:heartbeat"),
    kvCacheTtl: Math.max(KV_MIN_CACHE_TTL, int(env, "KV_CACHE_TTL", warnings)),
  };

  const usesForward =
    settings.overLimitAction === "forward" ||
    settings.missingRulesAction === "forward" ||
    settings.relayStaleAction === "forward";
  if (usesForward && settings.fallbackForwardTo === "") {
    warnings.push("an action is 'forward' but FALLBACK_FORWARD_TO is empty; those cases will defer");
  }
  return { settings, warnings };
}
