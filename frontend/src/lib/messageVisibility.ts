type Bounds = Pick<DOMRectReadOnly, "top" | "bottom" | "left" | "right">;

// No percentage threshold: even the beginning of a message taller than the
// viewport is enough to count it as seen. Merely touching an edge is not.
export function isMessagePartiallyVisible(viewport: Bounds, message: Bounds): boolean {
  return Math.min(viewport.bottom, message.bottom) > Math.max(viewport.top, message.top) &&
    Math.min(viewport.right, message.right) > Math.max(viewport.left, message.left);
}
