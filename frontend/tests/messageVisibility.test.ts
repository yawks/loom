import { strict as assert } from "node:assert";
import { test } from "node:test";
import { isMessagePartiallyVisible } from "../src/lib/messageVisibility.ts";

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
