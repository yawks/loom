import { strict as assert } from "node:assert";
import { test } from "node:test";
import { isLatestMessageVisibleNow, isMessagePartiallyVisible } from "../src/lib/messageVisibility.ts";

const viewport = { top: 100, bottom: 700, left: 50, right: 1000 };
const message = (top: number, bottom: number) => ({ top, bottom, left: 100, right: 950 });

test("the newest message counts as seen even when only its beginning is visible", () => {
  assert.equal(isMessagePartiallyVisible(viewport, message(699, 900)), true);
  assert.equal(isMessagePartiallyVisible(viewport, message(650, 2000)), true);
});

test("a message taller than the viewport does not need to be entirely visible", () => {
  assert.equal(isMessagePartiallyVisible(viewport, message(50, 2000)), true);
  assert.equal(isMessagePartiallyVisible(viewport, message(-500, 101)), true);
});

test("hidden messages and messages merely touching viewport edges are not read", () => {
  assert.equal(isMessagePartiallyVisible(viewport, message(700, 900)), false);
  assert.equal(isMessagePartiallyVisible(viewport, message(800, 900)), false);
  assert.equal(isMessagePartiallyVisible(viewport, message(0, 100)), false);
  assert.equal(isMessagePartiallyVisible(viewport, { ...message(200, 300), left: 1000, right: 1200 }), false);
});

test("trailing reactions below the viewport do not prevent reading a visible message", () => {
  assert.equal(isMessagePartiallyVisible(viewport, message(500, 680)), true);
  assert.equal(isMessagePartiallyVisible(viewport, message(500, 800)), true);
});

test("focus return checks current geometry without waiting for another intersection event", () => {
  const root = { getBoundingClientRect: () => viewport };
  let bounds = message(800, 900);
  const latest = { getBoundingClientRect: () => bounds };
  const findLatest = () => latest;
  assert.equal(isLatestMessageVisibleNow(root, findLatest), false);
  // The app returns to the foreground after layout/scroll settled. No new
  // intersection callback is required to make the read attempt eligible.
  bounds = message(650, 900);
  assert.equal(isLatestMessageVisibleNow(root, findLatest), true);
});

test("a focus-time query refresh can replace the last message DOM node", () => {
  const root = { getBoundingClientRect: () => viewport };
  let latest: { getBoundingClientRect(): ReturnType<typeof message> } | null = {
    getBoundingClientRect: () => message(800, 900),
  };
  const findLatest = () => latest;
  assert.equal(isLatestMessageVisibleNow(root, findLatest), false);
  latest = null;
  assert.equal(isLatestMessageVisibleNow(root, findLatest), false);
  latest = { getBoundingClientRect: () => message(500, 800) };
  assert.equal(isLatestMessageVisibleNow(root, findLatest), true);
  assert.equal(isLatestMessageVisibleNow(null, findLatest), false);
});
