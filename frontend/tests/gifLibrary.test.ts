import { strict as assert } from "node:assert";
import { test } from "node:test";
import { GifSearchError, gifMarkdown, searchGifs } from "../src/lib/gifLibrary.ts";

const gifs = [
  { id: "b", title: "Happy", images: { original: { url: "https://media.giphy.com/b/giphy.gif?cid=test&rid=gif" }, fixed_width: { url: "https://media.giphy.com/b/200w.gif?cid=test" } } },
  { id: "a", title: "", images: { original: { url: "https://media.giphy.com/a/giphy.gif" } } },
];

test("GIF search uses direct GIPHY requests, exact search terms and original ordered URLs", async () => {
  const originalFetch = globalThis.fetch;
  let requestUrl = "";
  let options: RequestInit | undefined;
  globalThis.fetch = async (input, init) => {
    requestUrl = String(input);
    options = init;
    return Response.json({ data: gifs, meta: { status: 200 } });
  };
  try {
    const results = await searchGifs("bonjour @chat", "test-key", "fr-FR", new AbortController().signal);
    assert.deepEqual(results.map((gif) => gif.id), ["b", "a"]);
    assert.equal(results[0].url, gifs[0].images.original.url);
    assert.equal(results[0].previewUrl, gifs[0].images.fixed_width.url);
    assert.equal(results[1].title, "GIF");
    const url = new URL(requestUrl);
    assert.equal(url.origin, "https://api.giphy.com");
    assert.equal(url.pathname, "/v1/gifs/search");
    assert.equal(url.searchParams.get("q"), "bonjour @chat");
    assert.equal(url.searchParams.get("api_key"), "test-key");
    assert.equal(url.searchParams.get("lang"), "fr");
    assert.equal(url.searchParams.get("rating"), "pg");
    assert.equal(options?.cache, "no-store");
    assert.equal(options?.credentials, "omit");
    assert.equal(options?.referrerPolicy, "no-referrer");
    await searchGifs("", "test-key", "en", new AbortController().signal);
    assert.equal(new URL(requestUrl).pathname, "/v1/gifs/trending");
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("GIF search distinguishes missing/invalid keys, quota and invalid API responses", async () => {
  const originalFetch = globalThis.fetch;
  try {
    await assert.rejects(searchGifs("", "", "en", new AbortController().signal),
      (error: unknown) => error instanceof GifSearchError && error.reason === "key");
    for (const [status, reason] of [[403, "key"], [429, "quota"], [503, "network"]] as const) {
      globalThis.fetch = async () => new Response("", { status });
      await assert.rejects(searchGifs("", "test-key", "en", new AbortController().signal),
        (error: unknown) => error instanceof GifSearchError && error.reason === reason);
    }
    globalThis.fetch = async () => Response.json({ meta: { status: 200 } });
    await assert.rejects(searchGifs("", "test-key", "en", new AbortController().signal));
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("GIF insertion uses a canonical Markdown image with safe delimiters", () => {
  assert.equal(gifMarkdown({
    id: "test", title: "Happy [cat]\n",
    url: "https://media.giphy.com/id/giphy.gif?cid=abc&x=(test)", previewUrl: "",
  }), "![Happy  cat](https://media.giphy.com/id/giphy.gif?cid=abc&x=(test))");
});
