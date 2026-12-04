// Queue message body:
//
//   <header JSON>\n<raw message, only when storage is "inline">
//
// JSON.stringify never emits a raw newline, so the first 0x0A ends the header.

export interface EnvelopeHeader {
  v: 1;
  id: string;
  from: string;
  to: string;
  size: number;
  received_at: number; // unix milliseconds
  storage: "inline" | "kv";
  kv_key?: string;
  /** Message-ID header, used with `to` to drop duplicates. */
  message_id?: string;
}

const encoder = new TextEncoder();

export function encodeEnvelope(header: EnvelopeHeader, raw?: Uint8Array): Uint8Array {
  const head = encoder.encode(`${JSON.stringify(header)}\n`);
  const body = header.storage === "inline" && raw ? raw : new Uint8Array(0);
  const out = new Uint8Array(head.byteLength + body.byteLength);
  out.set(head, 0);
  out.set(body, head.byteLength);
  return out;
}

export function kvKeyFor(id: string): string {
  return `msg:${id}`;
}
