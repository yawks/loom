import type { Editor } from "@tiptap/core";

export type ComposerLinkSelection = { from: number; to: number };

// The URL input takes focus away from the editor. Apply the link to the
// selection captured before opening it, not to a potentially moved cursor.
export function applyComposerLink(editor: Editor, href: string, selection: ComposerLinkSelection): boolean {
  const chain = editor.chain().setTextSelection(selection);
  const insideLink = editor.state.doc.resolve(selection.from).marks().some((mark) => mark.type.name === "link");
  if (selection.from !== selection.to || insideLink) {
    return chain.extendMarkRange("link").setLink({ href }).run();
  }
  // With no selected label, insert the URL itself rather than silently doing
  // nothing (setting a stored mark alone does not insert visible content).
  return chain.insertContent({
    type: "text",
    text: href,
    marks: [{ type: "link", attrs: { href } }],
  }).unsetMark("link").setMeta("preventAutolink", true).run();
}
