import { strict as assert } from "node:assert";
import { test } from "node:test";
import { readFileSync } from "node:fs";
import { buildAIPrompt, selectAIConnection, validateAIActions } from "../src/lib/aiPrompt.ts";

test("AI handoff preserves selected Unicode text and excludes quoted text by default", () => {
  const body = "Bonjour 👋\nDisponibilité jeudi à 14 h ? & q=test";
  assert.equal(buildAIPrompt("  Prépare une réponse  ", body),
    `Prépare une réponse\n\n<message>\n${body}\n</message>`);
  assert.equal(buildAIPrompt("Résume", body, "Message cité"),
    `Résume\n\n<quoted-message>\nMessage cité\n</quoted-message>\n\n<message>\n${body}\n</message>`);
  assert.equal(buildAIPrompt("Résume", body, " \n"), buildAIPrompt("Résume", body));
});

test("saved actions reject corrupt settings and duplicate IDs, allowing deletion of all actions", () => {
  for (const value of [undefined, null, {}, [{ id: "x", name: "test" }], [
    { id: "x", name: "a", instruction: "a" }, { id: "x", name: "b", instruction: "b" },
  ], [{ id: "", name: "a", instruction: "b" }]]) {
    assert.equal(validateAIActions(value), null);
  }
  assert.deepEqual(validateAIActions([]), []);
  assert.deepEqual(validateAIActions([{ id: "x", name: "Ma consigne", instruction: "Analyse", extra: "not retained" }]),
    [{ id: "x", name: "Ma consigne", instruction: "Analyse" }]);
});

test("all message action surfaces pass canonical message text, and preview is mounted outside virtualized lists", () => {
  for (const file of ["MessageBubbleItem", "MessageIRCItem", "ThreadView", "MessageAttachments"]) {
    const source = readFileSync(new URL(`../src/components/${file}.tsx`, import.meta.url), "utf8");
    const actionCount = (source.match(/<MessageActions\b/g) ?? []).length;
    assert.ok(actionCount > 0);
    assert.equal((source.match(/\baiMessage=\{/g) ?? []).length, actionCount, file);
  }
  const app = readFileSync(new URL("../src/App.tsx", import.meta.url), "utf8");
  assert.match(app, /<AIMessageDialog\s*\/>/);
  const store = readFileSync(new URL("../src/lib/aiStore.ts", import.meta.url), "utf8");
  assert.match(store, /partialize: \(\{ disabledConnections, defaultConnectionId, actions \}\) => \(\{ disabledConnections, defaultConnectionId, actions \}\)/);
});

test("settings default is used by the preview, with safe fallback for disabled or removed destinations", () => {
  const connections = [{ id: "chat" }, { id: "code" }];
  assert.equal(selectAIConnection(connections, [], "code")?.id, "code");
  assert.equal(selectAIConnection(connections, [], "code", "chat")?.id, "chat");
  assert.equal(selectAIConnection(connections, ["code"], "code")?.id, "chat");
  assert.equal(selectAIConnection(connections, [], "removed")?.id, "chat");
  assert.equal(selectAIConnection(connections, ["chat", "code"], "code"), undefined);
  assert.equal(selectAIConnection([], [], "code"), undefined);
});
test("AI translations have matching keys in French and English", () => {
  const en = JSON.parse(readFileSync(new URL("../src/locales/en/translation.json", import.meta.url), "utf8"));
  const fr = JSON.parse(readFileSync(new URL("../src/locales/fr/translation.json", import.meta.url), "utf8"));
  const keys = (value: Record<string, unknown>) => Object.keys(value).filter((key) => key.startsWith("ai_")).sort();
  assert.deepEqual(keys(en), keys(fr));
});

test("AI action is immediately before the overflow menu in the shared message toolbar", () => {
  const source = readFileSync(new URL("../src/components/MessageActions.tsx", import.meta.url), "utf8");
  assert.match(source, /<Sparkles\b[^>]*\/>\s*<\/Button>\s*\)\}\s*\{\(isFromMe \|\| showDeleteForAll \|\| onDownload \|\| onCopy\) && \(\s*<Popover/);
});
