// The backend returns attachment contents as data URLs. Decode in memory:
// fetching these URLs is rejected by some native WebViews, even after a
// successful download. This is shared by PDF and Office previews.
export function dataUrlToBytes(dataUrl: string): Uint8Array<ArrayBuffer> {
  const comma = dataUrl.indexOf(",");
  if (!dataUrl.startsWith("data:") || comma < 0) {
    throw new Error("Invalid attachment data URL");
  }
  const metadata = dataUrl.slice(5, comma);
  const encoded = dataUrl.slice(comma + 1);
  return /;base64$/i.test(metadata)
    ? Uint8Array.from(atob(encoded), (character) => character.charCodeAt(0))
    : new TextEncoder().encode(decodeURIComponent(encoded));
}

// Native media players can reject large data URLs. Decode small base64 chunks
// into a Blob without fetching the data URL or creating a huge temporary array.
export function dataUrlToBlob(dataUrl: string): Blob {
  const comma = dataUrl.indexOf(",");
  if (!dataUrl.startsWith("data:") || comma < 0) {
    throw new Error("Invalid attachment data URL");
  }
  const metadata = dataUrl.slice(5, comma);
  const type = metadata.split(";")[0];
  if (!/;base64$/i.test(metadata)) {
    return new Blob([dataUrlToBytes(dataUrl)], { type });
  }
  const chunks: Uint8Array<ArrayBuffer>[] = [];
  const chunkSize = 64 * 1024; // Multiple of four to preserve base64 boundaries.
  for (let offset = comma + 1; offset < dataUrl.length; offset += chunkSize) {
    chunks.push(dataUrlToBytes(`data:;base64,${dataUrl.slice(offset, offset + chunkSize)}`));
  }
  return new Blob(chunks, { type });
}
