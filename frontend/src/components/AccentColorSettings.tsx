import { Check, Pipette } from "lucide-react";
import { useTranslation } from "react-i18next";

import { ACCENT_PRESETS } from "@/lib/accentColor";
import { useAppStore } from "@/lib/store";
import { cn } from "@/lib/utils";

const swatchClass = "relative flex h-8 w-8 items-center justify-center rounded-full border border-black/10 text-white transition-shadow";
const selectedClass = "ring-2 ring-foreground ring-offset-2 ring-offset-background";

export function AccentColorSettings() {
  const { t } = useTranslation();
  const accentColor = useAppStore((state) => state.accentColor);
  const setAccentColor = useAppStore((state) => state.setAccentColor);
  const isCustom = !ACCENT_PRESETS.some((preset) => preset.color === accentColor);

  return (
    <div className="accent-color-settings space-y-3">
      <div className="text-sm font-semibold">{t("accent_color")}</div>
      <div className="accent-color-settings__swatches flex flex-wrap items-center gap-3" role="group" aria-label={t("accent_color")}>
        {ACCENT_PRESETS.map(({ name, color }) => (
          <button
            key={name}
            type="button"
            title={t(`accent_color_${name}`)}
            aria-label={t(`accent_color_${name}`)}
            aria-pressed={accentColor === color}
            className={cn("accent-color-settings__swatch focus-visible:outline-2 focus-visible:outline-offset-4 focus-visible:outline-ring", swatchClass, accentColor === color && selectedClass)}
            style={{ backgroundColor: color }}
            onClick={() => setAccentColor(color)}
          >
            {accentColor === color && <Check className="h-4 w-4" />}
          </button>
        ))}
        <label
          title={t("accent_color_custom")}
          className={cn(
            "accent-color-settings__custom cursor-pointer focus-within:outline-2 focus-within:outline-offset-4 focus-within:outline-ring",
            swatchClass,
            isCustom ? selectedClass : "border-dashed border-muted-foreground text-muted-foreground",
          )}
          style={isCustom ? { backgroundColor: accentColor } : undefined}
        >
          <Pipette className={cn("h-4 w-4", isCustom && "drop-shadow-[0_0_1px_black]")} />
          <input
            type="color"
            aria-label={t("accent_color_custom")}
            value={accentColor}
            className="absolute inset-0 h-full w-full cursor-pointer opacity-0"
            onChange={(event) => setAccentColor(event.target.value)}
          />
        </label>
      </div>
      <p className="accent-color-settings__hint text-xs text-muted-foreground">{t("accent_color_hint")}</p>
    </div>
  );
}
