// This external media catalogue is independent of messaging providers.
// GIPHY requires direct client requests: no backend proxy, persistent response
// cache, downloaded files, or rewriting of the media URLs returned by its API.
export interface LibraryGif {
  id: string;
  title: string;
  url: string;
  previewUrl: string;
}

export class GifSearchError extends Error {
  readonly reason: "key" | "quota" | "network";
  constructor(status: number) {
    super("GIF search failed");
    this.reason = status === 401 || status === 403 ? "key" : status === 429 ? "quota" : "network";
  }
}

interface GifResponse {
  data?: Array<{
    id: string;
    title: string;
    images: {
      original: { url: string };
      fixed_width?: { url: string };
    };
  }>;
  meta?: { status: number };
}

export async function searchGifs(
  query: string, apiKey: string, language: string, signal: AbortSignal,
): Promise<LibraryGif[]> {
  if (!apiKey.trim()) throw new GifSearchError(401);
  const params = new URLSearchParams({
    api_key: apiKey.trim(),
    limit: "24",
    rating: "pg",
  });
  if (query.trim()) {
    params.set("q", query);
    params.set("lang", language.split("-")[0]);
  }
  const endpoint = query.trim() ? "search" : "trending";
  const response = await fetch(`https://api.giphy.com/v1/gifs/${endpoint}?${params}`, {
    signal,
    credentials: "omit",
    referrerPolicy: "no-referrer",
    cache: "no-store",
  });
  if (!response.ok) throw new GifSearchError(response.status);
  const data = await response.json() as GifResponse;
  if (data.meta?.status !== 200 || !Array.isArray(data.data)) {
    throw new GifSearchError(data.meta?.status ?? 500);
  }
  // Preserve GIPHY's ranking and exact media URLs, including query parameters.
  return data.data.map((gif) => ({
    id: gif.id,
    title: gif.title || "GIF",
    url: gif.images.original.url,
    previewUrl: gif.images.fixed_width?.url || gif.images.original.url,
  }));
}

export function gifMarkdown(gif: LibraryGif): string {
  // A provider-neutral Markdown image. Media URLs must stay byte-for-byte
  // unchanged, including their query parameters, across both composer modes.
  const title = gifAltText(gif);
  return `![${title}](${gif.url})`;
}

export function gifAltText(gif: LibraryGif): string {
  return gif.title.replace(/[\\[\]\r\n]/g, " ").trim() || "GIF";
}
