import { strict as assert } from "node:assert";
import { test } from "node:test";
import { Editor } from "@tiptap/core";
import StarterKit from "@tiptap/starter-kit";
import { Markdown } from "@tiptap/markdown";
import { applyComposerLink } from "../src/lib/composerLink.ts";

function createEditor() {
  return new Editor({
    element: null,
    extensions: [StarterKit, Markdown],
    content: { type: "doc", content: [
      { type: "paragraph", content: [{ type: "text", text: "bonjour monde" }] },
    ] },
  });
}

test("link uses the selection captured before the URL input takes focus", () => {
  const editor = createEditor();
  try {
    editor.commands.setTextSelection(14);
    assert.ok(applyComposerLink(editor, "https://example.com", { from: 1, to: 8 }));
    assert.equal(editor.getMarkdown(), "[bonjour](https://example.com) monde");
  } finally {
    editor.destroy();
  }
});

test("link without selected text inserts a visible URL and leaves following text unlinked", () => {
  const editor = createEditor();
  try {
    assert.ok(applyComposerLink(editor, "https://example.com", { from: 14, to: 14 }));
    editor.commands.insertContent({ type: "text", text: " suite" });
    assert.equal(editor.getMarkdown(), "bonjour monde[https://example.com](https://example.com) suite");
  } finally {
    editor.destroy();
  }
});

test("link at an existing link updates its destination", () => {
  const editor = createEditor();
  try {
    applyComposerLink(editor, "https://old.example.com", { from: 1, to: 8 });
    editor.commands.setTextSelection(14);
    assert.ok(applyComposerLink(editor, "https://new.example.com", { from: 4, to: 4 }));
    assert.equal(editor.getMarkdown(), "[bonjour](https://new.example.com) monde");
  } finally {
    editor.destroy();
  }
});
