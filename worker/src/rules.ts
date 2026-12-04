export interface DomainRule {
  /** Accept any local part at this domain. */
  catch_all?: boolean;
  /** Strip "+tag" before matching (default: true when a separator is set). */
  subaddressing?: boolean;
}

export interface RulesDocument {
  version: 1;
  generated_at?: string;
  source?: string;
  /** Exact addresses that exist (accounts, aliases, groups, lists...). */
  recipients?: string[];
  /** Domains handled here. Domains of `recipients` are implied. */
  domains?: Record<string, DomainRule>;
  /** Characters that start a sub-address tag. Default "+"; "" disables. */
  subaddress_separator?: string;
  /** "user@example.com" (exact) or "@example.com" (domain + subdomains). */
  deny_senders?: string[];
  /** Addresses that exist but must not receive external mail. */
  deny_recipients?: string[];
}

export interface CompiledRules {
  generatedAt: string;
  recipients: Set<string>;
  domains: Map<string, DomainRule>;
  separator: string;
  denySenderAddresses: Set<string>;
  denySenderDomains: string[];
  denyRecipients: Set<string>;
}

export type RejectCode =
  | "invalid_address"
  | "sender_denied"
  | "recipient_denied"
  | "unknown_domain"
  | "unknown_recipient";

export type Verdict = { ok: true } | { ok: false; code: RejectCode; reason: string };

export class RulesError extends Error {}

export function splitAddress(addr: string): { local: string; domain: string } | null {
  const a = addr.trim().toLowerCase();
  const at = a.lastIndexOf("@");
  if (at <= 0 || at === a.length - 1) return null;
  return { local: a.slice(0, at), domain: a.slice(at + 1) };
}

function stringList(v: unknown, field: string): string[] {
  if (v === undefined || v === null) return [];
  if (!Array.isArray(v)) throw new RulesError(`${field} must be an array`);
  return v.map((x, i) => {
    if (typeof x !== "string") throw new RulesError(`${field}[${i}] must be a string`);
    return x.trim().toLowerCase();
  }).filter((x) => x !== "");
}

export function compileRules(input: unknown): CompiledRules {
  if (typeof input !== "object" || input === null || Array.isArray(input)) {
    throw new RulesError("rules must be a JSON object");
  }
  const doc = input as Record<string, unknown>;
  if (doc.version !== 1) throw new RulesError(`unsupported rules version ${String(doc.version)}`);

  const recipients = new Set<string>();
  const domains = new Map<string, DomainRule>();
  for (const r of stringList(doc.recipients, "recipients")) {
    const parts = splitAddress(r);
    if (!parts) throw new RulesError(`invalid recipient address: ${r}`);
    recipients.add(`${parts.local}@${parts.domain}`);
    if (!domains.has(parts.domain)) domains.set(parts.domain, {});
  }

  if (doc.domains !== undefined && doc.domains !== null) {
    if (typeof doc.domains !== "object" || Array.isArray(doc.domains)) {
      throw new RulesError("domains must be an object");
    }
    for (const [name, rule] of Object.entries(doc.domains as Record<string, unknown>)) {
      const d = name.trim().toLowerCase();
      if (d === "" || d.includes("@")) throw new RulesError(`invalid domain: ${name}`);
      const r = (rule ?? {}) as Record<string, unknown>;
      if (typeof r !== "object" || Array.isArray(r)) throw new RulesError(`domains.${name} must be an object`);
      domains.set(d, {
        catch_all: r.catch_all === true,
        subaddressing: r.subaddressing === undefined ? undefined : r.subaddressing === true,
      });
    }
  }

  let separator = "+";
  if (doc.subaddress_separator !== undefined) {
    if (typeof doc.subaddress_separator !== "string") {
      throw new RulesError("subaddress_separator must be a string");
    }
    separator = doc.subaddress_separator;
  }

  const denySenderAddresses = new Set<string>();
  const denySenderDomains: string[] = [];
  for (const s of stringList(doc.deny_senders, "deny_senders")) {
    if (s.startsWith("@")) {
      const d = s.slice(1);
      if (d === "") throw new RulesError("deny_senders entry '@' has no domain");
      denySenderDomains.push(d);
    } else {
      denySenderAddresses.add(s);
    }
  }

  return {
    generatedAt: typeof doc.generated_at === "string" ? doc.generated_at : "",
    recipients,
    domains,
    separator,
    denySenderAddresses,
    denySenderDomains,
    denyRecipients: new Set(stringList(doc.deny_recipients, "deny_recipients")),
  };
}

export function checkSender(rules: CompiledRules, from: string): Verdict {
  const addr = from.trim().toLowerCase();
  if (addr === "" || addr === "<>") return { ok: true }; // null sender (bounces)
  if (rules.denySenderAddresses.has(addr)) {
    return { ok: false, code: "sender_denied", reason: "5.7.1 Sender address rejected: Access denied" };
  }
  const parts = splitAddress(addr);
  if (parts) {
    for (const d of rules.denySenderDomains) {
      if (parts.domain === d || parts.domain.endsWith(`.${d}`)) {
        return { ok: false, code: "sender_denied", reason: "5.7.1 Sender domain rejected: Access denied" };
      }
    }
  }
  return { ok: true };
}

function stripSubaddress(local: string, separator: string): string | null {
  if (separator === "") return null;
  let cut = -1;
  for (const ch of separator) {
    const i = local.indexOf(ch);
    if (i > 0 && (cut === -1 || i < cut)) cut = i;
  }
  return cut > 0 ? local.slice(0, cut) : null;
}

export function checkRecipient(rules: CompiledRules, to: string): Verdict {
  const parts = splitAddress(to);
  if (!parts) {
    return { ok: false, code: "invalid_address", reason: "5.1.3 Bad recipient address syntax" };
  }
  const addr = `${parts.local}@${parts.domain}`;
  if (rules.denyRecipients.has(addr)) {
    return { ok: false, code: "recipient_denied", reason: "5.7.1 Recipient address rejected: Access denied" };
  }
  const domain = rules.domains.get(parts.domain);
  if (!domain) {
    return { ok: false, code: "unknown_domain", reason: "5.1.2 Recipient domain not accepted here" };
  }
  if (domain.catch_all || rules.recipients.has(addr)) return { ok: true };

  if (domain.subaddressing !== false) {
    const base = stripSubaddress(parts.local, rules.separator);
    if (base !== null) {
      const baseAddr = `${base}@${parts.domain}`;
      if (rules.denyRecipients.has(baseAddr)) {
        return { ok: false, code: "recipient_denied", reason: "5.7.1 Recipient address rejected: Access denied" };
      }
      if (rules.recipients.has(baseAddr)) return { ok: true };
    }
  }
  return { ok: false, code: "unknown_recipient", reason: "5.1.1 Recipient address rejected: User unknown" };
}
