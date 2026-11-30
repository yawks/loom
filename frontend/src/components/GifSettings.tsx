import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { BrowserOpenURL } from "@/lib/browser";
import { useAppStore } from "@/lib/store";

export function GifSettings() {
  const { t } = useTranslation();
  const apiKey = useAppStore((state) => state.gifApiKey);
  const setApiKey = useAppStore((state) => state.setGifApiKey);
  const [draft, setDraft] = useState(apiKey);

  return (
    <div className="space-y-3">
      <label htmlFor="gif-api-key" className="text-sm font-semibold">{t("gif_settings_title")}</label>
      <form className="flex gap-2" onSubmit={(event) => {
        event.preventDefault();
        setApiKey(draft);
      }}>
        <Input id="gif-api-key" type="password" autoComplete="new-password" value={draft}
          onChange={(event) => setDraft(event.target.value)} aria-describedby="gif-api-key-help" />
        <Button type="submit" disabled={draft.trim() === apiKey}>{t("gif_save_key")}</Button>
        {apiKey && <Button type="button" variant="outline" onClick={() => {
          setApiKey("");
          setDraft("");
        }}>{t("gif_remove_key")}</Button>}
      </form>
      <p id="gif-api-key-help" className="text-xs text-muted-foreground">{t("gif_settings_help")}</p>
      <Button variant="link" className="h-auto p-0" onClick={() => void BrowserOpenURL("https://developers.giphy.com/dashboard/")}>
        {t("gif_get_key")}
      </Button>
    </div>
  );
}
