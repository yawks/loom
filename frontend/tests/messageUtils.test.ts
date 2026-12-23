import { strict as assert } from "node:assert";
import { test } from "node:test";
import type { models } from "../wailsjs/go/models";
import { formatConversationTimestamp, getSenderDisplayName, startsMessageGroup } from "../src/lib/messageUtils.ts";

test("own phone number falls back to the translated self label", () => {
  const translate = (key: string) => key === "you" ? "Vous" : key;

  assert.equal(getSenderDisplayName("+33 6 50 40 12 44", "self", true, translate), "Vous");
  assert.equal(getSenderDisplayName("Mathieu", "self", true, translate), "Mathieu");
});

test("conversation timestamps go from time to yesterday, weekday, then date", () => {
  const now = new Date(2026, 11, 23, 0, 30);
  const format = (date: Date) => formatConversationTimestamp(date, "fr", (key) => key, now);
  assert.equal(format(new Date(2026, 11, 23, 0, 5)), "00:05");
  assert.equal(format(new Date(2026, 11, 22, 23, 59)), "yesterday");
  assert.equal(format(new Date(2026, 11, 21, 12)), "lun.");
  assert.equal(format(new Date(2026, 11, 16, 12)), "16/12");
  assert.equal(format(new Date(2025, 11, 23, 12)), "23/12/25");
  assert.equal(format(new Date(NaN)), "");
});

test("message groups break on sender, day, call, or a five-minute gap", () => {
  const at = (minute: number, extra = {}) => ({
    senderId: "a", isFromMe: false, timestamp: new Date(2026, 11, 23, 0, minute), ...extra,
  }) as unknown as models.Message;
  assert.equal(startsMessageGroup(at(10), null), true);
  assert.equal(startsMessageGroup(at(10), at(8)), false);
  assert.equal(startsMessageGroup(at(10), at(5)), true);
  assert.equal(startsMessageGroup(at(1), at(-1)), true);
  assert.equal(startsMessageGroup(at(10), at(9, { senderId: "b" })), true);
  assert.equal(startsMessageGroup(at(10), at(9, { isFromMe: true })), true);
  assert.equal(startsMessageGroup(at(10), at(9, { callType: "voice" })), true);
});
