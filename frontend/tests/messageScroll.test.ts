import { strict as assert } from "node:assert";
import { test } from "node:test";
import { canScrollMessageList, isAtMessageListBottom, openingMessageScrollTop, positionOpeningMessageList } from "../src/lib/messageScroll.ts";

test("opening a timeline without unread messages reaches its actual bottom", () => {
  assert.equal(openingMessageScrollTop(3000, 600), 2400);
  assert.equal(openingMessageScrollTop(300, 600), 0);
});

test("a tall unread block starts at the unread boundary", () => {
  assert.equal(openingMessageScrollTop(3000, 600, 1200), 1200);
  assert.equal(openingMessageScrollTop(4000, 600, 1200), 1200);
});

test("unread content that fits opens at the bottom without extra empty space", () => {
  assert.equal(openingMessageScrollTop(3000, 600, 2700), 2400);
  assert.equal(openingMessageScrollTop(3000, 600, 2400), 2400);
  assert.equal(openingMessageScrollTop(300, 600, 100), 0);
});

test("a click without scrolling preserves the live edge, but dragging away does not", () => {
  assert.equal(isAtMessageListBottom(3000, 2400, 600), true);
  assert.equal(isAtMessageListBottom(3000, 2399, 600), true);
  assert.equal(isAtMessageListBottom(3000, 2300, 600), false);
  assert.equal(isAtMessageListBottom(300, 0, 600), true);
});

test("input cannot leave the bottom of a conversation that fits in the viewport", () => {
  assert.equal(canScrollMessageList(400, 872), false);
  // A min-height: 100% list fills the viewport even with only three messages.
  assert.equal(canScrollMessageList(872, 872), false);
  assert.equal(canScrollMessageList(873, 872), false);
  assert.equal(canScrollMessageList(3000, 872), true);
});

function timeline(scrollHeight = 3000, clientHeight = 600) {
  // Coordinates deliberately differ from document origin. Target coordinates
  // move with scrolling, as getBoundingClientRect does in a real browser.
  let scrollTop = 0;
  const scroller = {
    scrollHeight,
    clientHeight,
    get scrollTop() { return scrollTop; },
    set scrollTop(value: number) {
      scrollTop = Math.max(0, Math.min(value, scroller.scrollHeight - scroller.clientHeight));
    },
    getBoundingClientRect: () => ({ top: 150 } as DOMRect),
  };
  const unread = {
    contentTop: 1200,
    getBoundingClientRect: () => ({ top: 150 + unread.contentTop - scroller.scrollTop } as DOMRect),
  };
  return { scroller, unread };
}

test("bottom following includes late reactions and rich previews, and viewport resizes", () => {
  const { scroller } = timeline();
  for (const height of [3000, 3028, 3500, 3200]) {
    scroller.scrollHeight = height;
    assert.equal(positionOpeningMessageList(scroller), true);
    assert.equal(scroller.scrollTop + scroller.clientHeight, height);
  }
  scroller.clientHeight = 400;
  positionOpeningMessageList(scroller);
  assert.equal(scroller.scrollTop, 2800);
});

test("bottom positioning reaches reactions laid out during the scroll assignment", () => {
  let height = 3000;
  let top = 0;
  const scroller = {
    get scrollHeight() { return height; },
    clientHeight: 600,
    get scrollTop() { return top; },
    set scrollTop(value: number) {
      // The write forces pending descendant layout, after the caller measured
      // the list. This used to stop one reaction row short and return false.
      height = 3028;
      top = Math.min(value, height - this.clientHeight);
    },
    getBoundingClientRect: () => ({ top: 150 } as DOMRect),
  };
  assert.equal(positionOpeningMessageList(scroller), true);
  assert.equal(scroller.scrollTop, 2428);
});

test("a second correction reaches the bottom after a deferred layout commit", () => {
  let layoutCommitted = false;
  let top = 2400;
  const scroller = {
    scrollHeight: 3028,
    clientHeight: 600,
    get scrollTop() { return top; },
    set scrollTop(value: number) {
      top = Math.min(value, layoutCommitted ? 2428 : 2400);
    },
    getBoundingClientRect: () => ({ top: 150 } as DOMRect),
  };
  assert.equal(positionOpeningMessageList(scroller), false);
  layoutCommitted = true;
  assert.equal(positionOpeningMessageList(scroller), true);
  assert.equal(scroller.scrollTop, 2428);
});

test("the unread divider stays at the viewport top as content above it grows", () => {
  const { scroller, unread } = timeline();
  assert.equal(positionOpeningMessageList(scroller, unread), false);
  assert.equal(scroller.scrollTop, 1200);
  unread.contentTop += 340;
  scroller.scrollHeight += 340;
  positionOpeningMessageList(scroller, unread);
  assert.equal(scroller.scrollTop, 1540);
  assert.equal(unread.getBoundingClientRect().top, scroller.getBoundingClientRect().top);
});

test("short unread content switches from bottom to its divider when late content overflows", () => {
  const { scroller, unread } = timeline();
  unread.contentTop = 2700;
  assert.equal(positionOpeningMessageList(scroller, unread), true);
  assert.equal(scroller.scrollTop, 2400);
  scroller.scrollHeight += 700;
  assert.equal(positionOpeningMessageList(scroller, unread), false);
  assert.equal(scroller.scrollTop, 2700);
  // Shrinking a preview must clamp back to the real bottom, not leave a gap.
  scroller.scrollHeight = 3000;
  assert.equal(positionOpeningMessageList(scroller, unread), true);
  assert.equal(scroller.scrollTop, 2400);
});
