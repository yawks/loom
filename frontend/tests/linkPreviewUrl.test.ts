import { strict as assert } from "node:assert";
import { test } from "node:test";
import { extractFirstUrl } from "../src/lib/linkPreviewUrl.ts";

test("embedded GIFs and images do not generate a second HTML preview", () => {
  for (const url of [
    "https://media.giphy.com/media/id/giphy.gif?cid=abc&rid=giphy.gif",
    "https://example.com/image.png",
    "https://example.com/image_(animated).gif",
  ]) {
    assert.equal(extractFirstUrl(`![Animated image](${url})`), null);
    assert.equal(extractFirstUrl(`![Animated image](${url})\n\n${url}`), null);
    assert.equal(extractFirstUrl(`![Animated image](${url})\n\nhttps://example.org/article`),
      "https://example.org/article");
  }
});

test("reference images are excluded but reference links remain previewable", () => {
  assert.equal(extractFirstUrl("![GIF][media]\n\n[media]: https://example.com/image.gif"), null);
  assert.equal(extractFirstUrl("[Article][page]\n\n[page]: https://example.com/article"),
    "https://example.com/article");
});

test("ordinary links, including GIPHY page links, retain their previews", () => {
  for (const url of ["https://giphy.com/gifs/happy-id", "https://example.com/article"]) {
    assert.equal(extractFirstUrl(url), url);
    assert.equal(extractFirstUrl(`[Link](${url})`), url);
  }
  assert.equal(extractFirstUrl("See https://example.com/article."), "https://example.com/article");
  assert.equal(extractFirstUrl("No links"), null);
});

test("code examples do not generate link previews", () => {
  assert.equal(extractFirstUrl("`https://example.com/code`\n\n```\nhttps://example.com/fenced\n```"), null);
  assert.equal(extractFirstUrl("`https://example.com/code` https://example.org/article"),
    "https://example.org/article");
});
