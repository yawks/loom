/** Stylesheet accent (index.css); choosing it applies no override. */
export const DEFAULT_ACCENT_COLOR = "#5c4dd5";

export const ACCENT_PRESETS = [
  { name: "violet", color: DEFAULT_ACCENT_COLOR },
  { name: "blue", color: "#2563eb" },
  { name: "teal", color: "#0d8078" },
  { name: "green", color: "#2e7d32" },
  { name: "orange", color: "#c2500a" },
  { name: "red", color: "#cf2e2e" },
  { name: "pink", color: "#c42b7a" },
  { name: "gray", color: "#5b6472" },
] as const;

type HSL = readonly [hue: number, saturation: number, lightness: number];

const MIN_TEXT_CONTRAST = 4.5;
const DARK_BACKGROUND: HSL = [223, 16, 13];

export const isAccentColor = (value: unknown): value is string =>
  typeof value === "string" && /^#[0-9a-f]{6}$/i.test(value);

const hexToHsl = (hex: string): HSL => {
  const [r, g, b] = [1, 3, 5].map((start) => parseInt(hex.slice(start, start + 2), 16) / 255);
  const max = Math.max(r, g, b);
  const min = Math.min(r, g, b);
  const delta = max - min;
  const lightness = (max + min) / 2;
  if (delta === 0) return [0, 0, lightness * 100];
  const sector = max === r ? ((g - b) / delta + 6) % 6 : max === g ? (b - r) / delta + 2 : (r - g) / delta + 4;
  return [sector * 60, (delta / (1 - Math.abs(2 * lightness - 1))) * 100, lightness * 100];
};

const luminance = ([hue, saturation, lightness]: HSL): number => {
  const s = saturation / 100;
  const l = lightness / 100;
  const channel = (offset: number) => {
    const k = (offset + hue / 30) % 12;
    const value = l - s * Math.min(l, 1 - l) * Math.max(-1, Math.min(k - 3, 9 - k, 1));
    return value <= 0.04045 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * channel(0) + 0.7152 * channel(8) + 0.0722 * channel(4);
};

export const contrastRatio = (a: HSL, b: HSL): number => {
  const [darker, lighter] = [luminance(a), luminance(b)].sort((x, y) => x - y);
  return (lighter + 0.05) / (darker + 0.05);
};

/** Moves lightness in one direction until the colour is readable on every surface. */
const readableOn = ([hue, saturation, start]: HSL, surfaces: HSL[], step: 1 | -1): HSL => {
  let lightness = Math.min(99, Math.max(1, Math.round(start)));
  while (
    lightness > 0 && lightness < 100
    && surfaces.some((surface) => contrastRatio([hue, saturation, lightness], surface) < MIN_TEXT_CONTRAST)
  ) lightness += step;
  return [hue, saturation, lightness];
};

/** Theme colours derived from the chosen accent, adjusted to stay readable. */
export const accentPalette = (color: string, isDark: boolean): Record<string, HSL> => {
  const [rawHue, rawSaturation, lightness] = hexToHsl(color);
  const hue = Math.round(rawHue);
  const saturation = Math.round(rawSaturation);
  const tone = (maxSaturation: number, toneLightness: number): HSL =>
    [hue, Math.min(saturation, maxSaturation), toneLightness];

  if (isDark) {
    const ownMessage = tone(28, 31);
    const primary = readableOn([hue, Math.min(saturation, 90), Math.max(lightness, 70)], [ownMessage, DARK_BACKGROUND], 1);
    return {
      "--primary": primary,
      "--primary-foreground": tone(40, 10),
      "--ring": primary,
      "--own-message": ownMessage,
      "--own-message-foreground": tone(60, 96),
      "--sidebar-active": tone(30, 26),
      "--sidebar-active-foreground": tone(60, 95),
    };
  }
  const ownMessage = tone(80, 94);
  // Readable on the tint implies readable with white text on top.
  const primary = readableOn([hue, saturation, lightness], [ownMessage], -1);
  return {
    "--primary": primary,
    "--primary-foreground": [0, 0, 100],
    "--ring": primary,
    "--own-message": ownMessage,
    "--own-message-foreground": tone(40, 22),
    "--sidebar-active": tone(80, 96),
    "--sidebar-active-foreground": tone(45, 28),
  };
};

export const applyAccentColor = (root: HTMLElement, color: string, isDark: boolean): void => {
  const isDefault = !isAccentColor(color) || color.toLowerCase() === DEFAULT_ACCENT_COLOR;
  const palette = accentPalette(isDefault ? DEFAULT_ACCENT_COLOR : color, isDark);
  for (const [property, [hue, saturation, lightness]] of Object.entries(palette)) {
    if (isDefault) root.style.removeProperty(property);
    else root.style.setProperty(property, `${hue} ${saturation}% ${lightness}%`);
  }
};
