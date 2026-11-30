import { strict as assert } from "node:assert";
import { test } from "node:test";
import { MarkdownManager } from "@tiptap/markdown";
import StarterKit from "@tiptap/starter-kit";
import Image from "@tiptap/extension-image";
import { gifAltText, gifMarkdown } from "../src/lib/gifLibrary.ts";
import { composerInputMarkdown, composerMarkdown } from "../src/lib/composerMarkdown.ts";

const manager = new MarkdownManager({ extensions: [StarterKit] });
const serialize = manager.serialize.bind(manager);

test("remote GIF survives rich composer serialization and draft restoration", () => {
  const images = new MarkdownManager({ extensions: [StarterKit, Image] });
  const gif = { id: "test", title: "Happy [cat]", url: "https://media.giphy.com/id/giphy.gif?cid=abc&rid=giphy.gif", previewUrl: "" };
  const doc = { type: "doc", content: [
    { type: "paragraph", content: [{ type: "text", text: "Hello" }] },
    { type: "image", attrs: { src: gif.url, alt: gifAltText(gif) } },
  ] };
  const markdown = composerMarkdown(doc, images.serialize.bind(images));
  assert.ok(markdown.includes("![Happy  cat]("));
  const restored = images.parse(composerInputMarkdown(markdown));
  const image = restored.content?.find((node) => node.type === "image");
  assert.equal(image?.attrs?.src, gif.url);
  const fromMarkdownMode = images.parse(gifMarkdown(gif));
  assert.equal(fromMarkdownMode.content?.[0].attrs?.src, gif.url);
});

test("loading a draft preserves canonical blank lines and fenced code", () => {
  for (const count of [2, 3, 4, 5]) {
    const markdown = `one${"\n".repeat(count)}two`;
    assert.equal(composerMarkdown(manager.parse(composerInputMarkdown(markdown)), serialize), markdown);
  }
  const code = "```\na\n\nb\n```";
  assert.equal(composerInputMarkdown(code), code);
});

test("composer preserves paragraph and empty-line counts", () => {
  for (const count of [0, 1, 2, 4]) {
    const paragraph = (text: string) => ({ type: "paragraph", content: text ? [{ type: "text", text }] : [] });
    assert.equal(composerMarkdown({ type: "doc", content: [paragraph("one"),
      ...Array.from({ length: count }, () => paragraph("")), paragraph("two")] }, serialize),
    `one${"\n".repeat(count + 1)}two`);
  }
});

test("composer keeps inline formatting, hard breaks and code", () => {
  const doc = { type: "doc", content: [
    { type: "paragraph", content: [{ type: "text", text: "hello", marks: [{ type: "italic" }] },
      { type: "hardBreak" }, { type: "text", text: "-> & <" }] },
    { type: "codeBlock", content: [{ type: "text", text: "a\n\nb &gt;" }] },
  ] };
  const output = composerMarkdown(doc, serialize);
  assert.ok(output.includes("*hello*"));
  assert.ok(output.includes("-&gt; &amp; &lt;"));
  assert.ok(output.includes("a\n\nb &gt;"));
});
