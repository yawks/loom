import { strict as assert } from "node:assert";
import { test } from "node:test";
import { dataUrlToBlob, dataUrlToBytes } from "../src/lib/attachmentData.ts";
import { readFileSync } from "node:fs";

test("binary audio downloads use canonical MIME metadata and preserve MP3 frames", async () => {
  const bytes = Buffer.from([0xff, 0xfb, 0x90, 0xc4, 0, 0, 0, 0]);
  for (const type of ["application/octet-stream", ""]) {
    const blob = dataUrlToBlob(`data:${type};base64,${bytes.toString("base64")}`, "audio/mpeg");
    assert.equal(blob.type, "audio/mpeg");
    assert.deepEqual(Buffer.from(await blob.arrayBuffer()), bytes);
  }
  assert.equal(dataUrlToBlob("data:audio/ogg;base64,T2dnUw==", "audio/mpeg").type, "audio/ogg");
  assert.equal(dataUrlToBlob("data:application/octet-stream;base64,AA==").type, "application/octet-stream");
});

test("voice playback receives canonical MIME metadata and uses a revocable blob URL", () => {
  const player = readFileSync(new URL("../src/components/VoiceMessage.tsx", import.meta.url), "utf8");
  assert.match(player, /dataUrlToBlob\(data, attachment\.mimeType\)/);
  assert.match(player, /URL\.createObjectURL\(audioBlob\)/);
  assert.match(player, /URL\.revokeObjectURL\(objectUrl\)/);
  assert.doesNotMatch(player, /setAudioUrl\(data\)/);
  const attachments = readFileSync(new URL("../src/components/MessageAttachments.tsx", import.meta.url), "utf8");
  const players = attachments.match(/<VoiceMessage[\s\S]*?\/>/g) ?? [];
  assert.equal(players.length, 2);
  for (const source of players) assert.match(source, /mimeType: attachment\.mimeType/);
});

test("Office and PDF attachment bytes are preserved without fetching a data URL", () => {
  const originalFetch = globalThis.fetch;
  globalThis.fetch = () => { throw new Error("Not allowed to load local resource"); };
  try {
    const expected = Uint8Array.from([0x50, 0x4b, 3, 4, 0, 0x80, 0xff]);
    for (const mime of [
      "application/vnd.openxmlformats-officedocument.presentationml.presentation",
      "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
      "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
      "application/pdf",
    ]) {
      const data = `data:${mime};base64,${Buffer.from(expected).toString("base64")}`;
      const bytes = dataUrlToBytes(data);
      assert.deepEqual(bytes, expected);
      assert.deepEqual(new Uint8Array(bytes.buffer), expected);
    }
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("non-base64 text data remains supported", () => {
  assert.equal(new TextDecoder().decode(dataUrlToBytes("data:text/plain;charset=utf-8,caf%C3%A9")), "café");
});

test("invalid attachment payloads fail without leaking their contents", () => {
  for (const value of ["https://example.test/file", "", "data:application/pdf;base64"]) {
    assert.throws(() => dataUrlToBytes(value), /Invalid attachment data URL/);
  }
  assert.throws(() => dataUrlToBytes("data:application/pdf;base64,%%%"));
});

test("video blobs preserve bytes across base64 chunk boundaries without fetching", async () => {
  const { dataUrlToBlob } = await import("../src/lib/attachmentData.ts");
  const originalFetch = globalThis.fetch;
  globalThis.fetch = () => { throw new Error("Not allowed to load local resource"); };
  try {
    for (const size of [0, 1, 49151, 49152, 49153, 65 * 1024 * 1024 + 1]) {
      const expected = Buffer.alloc(size, 0xa5);
      if (size) expected[size - 1] = 42;
      const blob = dataUrlToBlob(`data:video/mp4;base64,${expected.toString("base64")}`);
      assert.equal(blob.type, "video/mp4");
      assert.equal(blob.size, size);
      assert.deepEqual(Buffer.from(await blob.arrayBuffer()), expected);
    }
    assert.equal(await dataUrlToBlob("data:text/plain,caf%C3%A9").text(), "café");
    assert.throws(() => dataUrlToBlob("invalid"), /Invalid attachment data URL/);
    assert.throws(() => dataUrlToBlob("data:video/mp4;base64,%%%"));
  } finally {
    globalThis.fetch = originalFetch;
  }
});
