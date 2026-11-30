import { strict as assert } from "node:assert";
import { test } from "node:test";

test("GIF API key is restored, saved trimmed and removable in local preferences", async () => {
  const previousWindow = globalThis.window;
  const values = new Map([["gifApiKey", JSON.stringify("restored-key")]]);
  Object.defineProperty(globalThis, "window", {
    configurable: true, value: {
      localStorage: {
        getItem: (key: string) => values.get(key) ?? null,
        setItem: (key: string, value: string) => values.set(key, value),
      },
    },
  });
  try {
    const { useAppStore } = await import("../src/lib/store.ts");
    assert.equal(useAppStore.getState().gifApiKey, "restored-key");
    useAppStore.getState().setGifApiKey("  new-key  ");
    assert.equal(useAppStore.getState().gifApiKey, "new-key");
    assert.equal(JSON.parse(values.get("gifApiKey")!), "new-key");
    useAppStore.getState().setGifApiKey("");
    assert.equal(useAppStore.getState().gifApiKey, "");
    assert.equal(JSON.parse(values.get("gifApiKey")!), "");
  } finally {
    Object.defineProperty(globalThis, "window", { configurable: true, value: previousWindow });
  }
});
