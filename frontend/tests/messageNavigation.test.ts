import { strict as assert } from "node:assert";
import { test } from "node:test";
import { shouldLoadMessageContext } from "../src/lib/messageNavigation.ts";

test("normal conversation opening never requests search context", () => {
  assert.equal(shouldLoadMessageContext(null, 0, true, new Map()), false);
  assert.equal(shouldLoadMessageContext(null, 1, false, new Map([["unread", 0]])), false);
});

test("an explicit target waits for the recent page instead of replacing its in-flight query", () => {
  assert.equal(shouldLoadMessageContext("unread", 0, false, new Map()), false);
  assert.equal(shouldLoadMessageContext("unread", 0, true, new Map()), false);
  assert.equal(shouldLoadMessageContext("unread", 1, true, new Map()), false);
  assert.equal(shouldLoadMessageContext("unread", 1, false, new Map([["unread", 0]])), false);
});

test("an explicit search outside loaded history still requests message context", () => {
  assert.equal(shouldLoadMessageContext("older", 1, false, new Map([["recent", 0]])), true);
});
