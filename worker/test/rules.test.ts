import assert from "node:assert/strict";
import { test } from "node:test";

import { encodeEnvelope } from "../src/envelope.ts";
import { checkRecipient, checkSender, compileRules, RulesError } from "../src/rules.ts";
import { DEFAULTS, loadSettings } from "../src/settings.ts";

const rules = compileRules({
  version: 1,
  recipients: ["Alice@Example.com", "postmaster@example.com", "team@example.net"],
  domains: {
    "example.org": { catch_all: true },
    "example.net": { subaddressing: false },
  },
  deny_senders: ["spammer@bad.test", "@evil.test"],
  deny_recipients: ["postmaster@example.com"],
});

test("exact recipients match case-insensitively", () => {
  assert.equal(checkRecipient(rules, "alice@example.com").ok, true);
  assert.equal(checkRecipient(rules, "ALICE@EXAMPLE.COM").ok, true);
});

test("unknown recipient at a known domain is 5.1.1", () => {
  const v = checkRecipient(rules, "bob@example.com");
  assert.equal(v.ok, false);
  assert.equal(!v.ok && v.code, "unknown_recipient");
  assert.match(!v.ok ? v.reason : "", /^5\.1\.1 /);
});

test("unknown domain is 5.1.2", () => {
  const v = checkRecipient(rules, "alice@other.test");
  assert.equal(!v.ok && v.code, "unknown_domain");
});

test("subaddressing strips +tag unless disabled for the domain", () => {
  assert.equal(checkRecipient(rules, "alice+news@example.com").ok, true);
  assert.equal(checkRecipient(rules, "team+x@example.net").ok, false);
  assert.equal(checkRecipient(rules, "+x@example.com").ok, false);
});

test("catch-all domain accepts any local part", () => {
  assert.equal(checkRecipient(rules, "anything@example.org").ok, true);
});

test("deny_recipients wins over recipients, including +tags", () => {
  assert.equal(!checkRecipient(rules, "postmaster@example.com").ok, true);
  const v = checkRecipient(rules, "postmaster+x@example.com");
  assert.equal(!v.ok && v.code, "recipient_denied");
});

test("deny_senders matches exact address and domain + subdomains", () => {
  assert.equal(checkSender(rules, "spammer@bad.test").ok, false);
  assert.equal(checkSender(rules, "other@bad.test").ok, true);
  assert.equal(checkSender(rules, "x@evil.test").ok, false);
  assert.equal(checkSender(rules, "x@mx.evil.test").ok, false);
  assert.equal(checkSender(rules, "x@notevil.test").ok, true);
  assert.equal(checkSender(rules, "").ok, true);
});

test("malformed recipient is rejected as invalid", () => {
  assert.equal(!checkRecipient(rules, "no-at-sign").ok, true);
  assert.equal(!checkRecipient(rules, "@example.com").ok, true);
});

test("invalid documents throw RulesError", () => {
  assert.throws(() => compileRules({ version: 2 }), RulesError);
  assert.throws(() => compileRules({ version: 1, recipients: "x" }), RulesError);
  assert.throws(() => compileRules({ version: 1, recipients: ["nope"] }), RulesError);
  assert.throws(() => compileRules([]), RulesError);
});

test("settings defaults and clamping", () => {
  const { settings, warnings } = loadSettings({});
  assert.equal(settings.inlineMaxBytes, DEFAULTS.INLINE_MAX_BYTES);
  assert.equal(settings.overLimitAction, "defer");
  assert.deepEqual(warnings, []);

  const odd = loadSettings({ INLINE_MAX_BYTES: "999999", DAILY_MESSAGE_LIMIT: "-1", OVER_LIMIT_ACTION: "drop" });
  assert.equal(odd.settings.inlineMaxBytes, 120_000);
  assert.equal(odd.settings.dailyMessageLimit, DEFAULTS.DAILY_MESSAGE_LIMIT);
  assert.equal(odd.settings.overLimitAction, "defer");
  assert.equal(odd.warnings.length, 3);

  assert.equal(loadSettings({ MAX_MESSAGE_BYTES: "0" }).settings.maxMessageBytes, 25 * 1024 * 1024);
});

test("envelope: header line then raw bytes; JSON never contains a raw newline", () => {
  const raw = new TextEncoder().encode("Subject: hi\r\n\r\nbody\n");
  const out = encodeEnvelope(
    { v: 1, id: "abc", from: "a\n@x", to: "b@y", size: raw.byteLength, received_at: 1, storage: "inline", message_id: "<1@x>" },
    raw,
  );
  const nl = out.indexOf(0x0a);
  const header = JSON.parse(new TextDecoder().decode(out.subarray(0, nl)));
  assert.equal(header.from, "a\n@x");
  assert.equal(header.message_id, "<1@x>");
  assert.deepEqual(out.subarray(nl + 1), raw);

  const kv = encodeEnvelope(
    { v: 1, id: "abc", from: "", to: "b@y", size: 5, received_at: 1, storage: "kv", kv_key: "msg:abc" },
    raw,
  );
  assert.equal(kv.indexOf(0x0a), kv.byteLength - 1);
});
