import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { Loader2 } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { GifSearchError, searchGifs, type LibraryGif } from "@/lib/gifLibrary";
import { useAppStore } from "@/lib/store";

export function GifPicker({ onSelect }: Readonly<{ onSelect: (gif: LibraryGif) => void }>) {
  const { t, i18n } = useTranslation();
  const apiKey = useAppStore((state) => state.gifApiKey);
  const [query, setQuery] = useState("");
  const [results, setResults] = useState<LibraryGif[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<"key" | "quota" | "network" | null>(null);
  const [retry, setRetry] = useState(0);

  useEffect(() => {
    if (!apiKey) return;
    const controller = new AbortController();
    const timer = window.setTimeout(async () => {
      try {
        const gifs = await searchGifs(query, apiKey, i18n.language, controller.signal);
        if (!controller.signal.aborted) setResults(gifs);
      } catch (error) {
        if (!controller.signal.aborted) setError(error instanceof GifSearchError ? error.reason : "network");
      } finally {
        if (!controller.signal.aborted) setLoading(false);
      }
    }, 350);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [query, retry, apiKey, i18n.language]);

  if (!apiKey) return (
    <div className="w-[352px] max-w-[calc(100vw-2rem)] p-6 text-center text-sm">
      {t("gif_key_missing")}
    </div>
  );

  return (
    <div className="flex h-[435px] w-[352px] max-w-[calc(100vw-2rem)] flex-col gap-2 p-3">
      <Input
        autoFocus
        type="search"
        value={query}
        maxLength={50}
        placeholder={t("search_gifs")}
        aria-label={t("search_gifs")}
        onChange={(event) => {
          setQuery(event.target.value);
          setLoading(true);
          setResults([]);
          setError(null);
        }}
      />
      <div className="min-h-0 flex-1 overflow-y-auto" aria-busy={loading}>
        {error && (
          <div role="alert" className="p-3 text-center text-sm">
            <p>{t(error === "key" ? "gif_key_invalid" : error === "quota" ? "gif_quota_error" : "gif_error")}</p>
            <Button variant="ghost" onClick={() => {
              setError(null);
              setLoading(true);
              setRetry((value) => value + 1);
            }}>{t("gif_retry")}</Button>
          </div>
        )}
        {loading ? (
          <div role="status" className="flex h-full items-center justify-center">
            <Loader2 className="h-5 w-5 animate-spin" aria-label={t("gif_loading")} />
          </div>
        ) : !error && results.length === 0 ? (
          <p role="status" className="p-4 text-center text-sm text-muted-foreground">{t("gif_empty")}</p>
        ) : (
          <div className="grid grid-cols-2 gap-2">
            {results.map((gif) => (
              <button
                key={gif.id}
                type="button"
                title={gif.title}
                aria-label={t("gif_select", { title: gif.title })}
                className="relative overflow-hidden rounded-md border bg-muted focus-visible:outline focus-visible:outline-2 focus-visible:outline-ring"
                onClick={() => onSelect(gif)}
              >
                <img src={gif.previewUrl} alt={gif.title} loading="lazy" referrerPolicy="no-referrer" className="h-28 w-full object-contain" />
              </button>
            ))}
          </div>
        )}
      </div>
      <div className="text-center text-xs font-semibold text-muted-foreground">Powered by GIPHY</div>
    </div>
  );
}
