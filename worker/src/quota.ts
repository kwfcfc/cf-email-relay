import { DurableObject } from "cloudflare:workers";

export interface QuotaLimits {
  dailyMessages: number;
  hourlyMessages: number;
  senderHourly: number;
  dailyKv: number;
  dailyKvBytes: number;
}

export interface AdmitRequest {
  now: number; // unix ms
  bytes: number;
  kv: boolean;
  senderDomain: string;
  limits: QuotaLimits;
}

export interface Usage {
  dayMessages: number;
  hourMessages: number;
  senderHourMessages: number;
  dayKv: number;
  dayKvBytes: number;
}

export type AdmitResult = { ok: true; usage: Usage } | { ok: false; limit: string; usage: Usage };

type Row = {
  messages: number;
  kv_count: number;
  kv_bytes: number;
};

const ZERO: Row = { messages: 0, kv_count: 0, kv_bytes: 0 };
const HOUR = 3600_000;
const DAY = 24 * HOUR;

/** Counts admitted messages per UTC day, UTC hour and sender domain. */
export class QuotaCounter extends DurableObject<Env> {
  private sql: SqlStorage;
  private lastPrune = 0;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.sql = ctx.storage.sql;
    this.sql.exec(`CREATE TABLE IF NOT EXISTS counters (
      bucket TEXT PRIMARY KEY,
      messages INTEGER NOT NULL DEFAULT 0,
      kv_count INTEGER NOT NULL DEFAULT 0,
      kv_bytes INTEGER NOT NULL DEFAULT 0,
      expires_at INTEGER NOT NULL
    )`);
  }

  private row(bucket: string): Row {
    const rows = this.sql
      .exec<Row>("SELECT messages, kv_count, kv_bytes FROM counters WHERE bucket = ?", bucket)
      .toArray();
    return rows[0] ?? ZERO;
  }

  private bump(bucket: string, kvCount: number, kvBytes: number, expiresAt: number): void {
    this.sql.exec(
      `INSERT INTO counters (bucket, messages, kv_count, kv_bytes, expires_at)
       VALUES (?, 1, ?, ?, ?)
       ON CONFLICT(bucket) DO UPDATE SET
         messages = messages + 1,
         kv_count = kv_count + excluded.kv_count,
         kv_bytes = kv_bytes + excluded.kv_bytes`,
      bucket,
      kvCount,
      kvBytes,
      expiresAt,
    );
  }

  // No awaits: the whole check-and-increment runs without interleaving.
  admit(req: AdmitRequest): AdmitResult {
    const iso = new Date(req.now).toISOString();
    const dayKey = `d:${iso.slice(0, 10)}`;
    const hourKey = `h:${iso.slice(0, 13)}`;
    const sender = req.senderDomain.slice(0, 255) || "<>";
    const senderKey = `s:${iso.slice(0, 13)}:${sender}`;

    const day = this.row(dayKey);
    const hour = this.row(hourKey);
    const snd = req.limits.senderHourly > 0 ? this.row(senderKey) : ZERO;
    const usage: Usage = {
      dayMessages: day.messages,
      hourMessages: hour.messages,
      senderHourMessages: snd.messages,
      dayKv: day.kv_count,
      dayKvBytes: day.kv_bytes,
    };

    const L = req.limits;
    const over = (limit: number, next: number) => limit > 0 && next > limit;
    let hit = "";
    if (over(L.dailyMessages, day.messages + 1)) hit = "DAILY_MESSAGE_LIMIT";
    else if (over(L.hourlyMessages, hour.messages + 1)) hit = "HOURLY_MESSAGE_LIMIT";
    else if (over(L.senderHourly, snd.messages + 1)) hit = "SENDER_HOURLY_LIMIT";
    else if (req.kv && over(L.dailyKv, day.kv_count + 1)) hit = "DAILY_KV_LIMIT";
    else if (req.kv && over(L.dailyKvBytes, day.kv_bytes + req.bytes)) hit = "DAILY_KV_BYTES_LIMIT";
    if (hit) return { ok: false, limit: hit, usage };

    const kvCount = req.kv ? 1 : 0;
    const kvBytes = req.kv ? req.bytes : 0;
    this.bump(dayKey, kvCount, kvBytes, req.now + 2 * DAY);
    this.bump(hourKey, 0, 0, req.now + 2 * HOUR);
    if (L.senderHourly > 0) this.bump(senderKey, 0, 0, req.now + 2 * HOUR);

    if (req.now - this.lastPrune > HOUR) {
      this.sql.exec("DELETE FROM counters WHERE expires_at < ?", req.now);
      this.lastPrune = req.now;
    }

    usage.dayMessages += 1;
    usage.hourMessages += 1;
    usage.senderHourMessages += L.senderHourly > 0 ? 1 : 0;
    usage.dayKv += kvCount;
    usage.dayKvBytes += kvBytes;
    return { ok: true, usage };
  }
}
