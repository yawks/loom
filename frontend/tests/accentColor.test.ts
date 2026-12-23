import assert from "node:assert/strict";
import test from "node:test";
import { ACCENT_PRESETS, accentPalette, applyAccentColor, contrastRatio, DEFAULT_ACCENT_COLOR, isAccentColor } from "../src/lib/accentColor";

const samples = [...ACCENT_PRESETS.map((p) => p.color), "#ffff00", "#00ff00", "#00ffff", "#0000ff", "#ff0000", "#ff00ff", "#ffffff", "#000000", "#808080"];

test("every accent stays readable in light and dark themes", () => {
  for (const color of samples) for (const isDark of [false, true]) {
    const p = accentPalette(color, isDark);
    const background = isDark ? [223, 16, 13] as const : [0, 0, 100] as const;
    const pairs = [
      [p["--primary"], background], [p["--primary"], p["--primary-foreground"]], [p["--primary"], p["--own-message"]],
      [p["--own-message"], p["--own-message-foreground"]], [p["--sidebar-active"], p["--sidebar-active-foreground"]],
    ] as const;
    pairs.forEach(([a, b], index) => assert.ok(contrastRatio(a, b) >= 4.5, `${color} dark=${isDark} pair ${index}: ${contrastRatio(a, b)}`));
  }
});

test("the default or an invalid accent restores the stylesheet colours", () => {
  const values = new Map<string, string>();
  const root = { style: { setProperty: (k: string, v: string) => values.set(k, v), removeProperty: (k: string) => values.delete(k) } } as unknown as HTMLElement;
  applyAccentColor(root, "#2563eb", false);
  assert.match(values.get("--primary") ?? "", /^\d+ \d+% \d+%$/);
  applyAccentColor(root, DEFAULT_ACCENT_COLOR, false);
  assert.equal(values.size, 0);
  applyAccentColor(root, "red;", true);
  assert.equal(values.size, 0);
  assert.equal(isAccentColor("#12345"), false);
});
