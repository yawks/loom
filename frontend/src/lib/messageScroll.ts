export function openingMessageScrollTop(scrollHeight: number, viewportHeight: number, unreadTop?: number): number {
  const bottom = Math.max(0, scrollHeight - viewportHeight);
  return unreadTop === undefined ? bottom : Math.max(0, Math.min(unreadTop, bottom));
}

export function isAtMessageListBottom(scrollHeight: number, scrollTop: number, viewportHeight: number): boolean {
  return scrollHeight - scrollTop - viewportHeight <= 2;
}

export function canScrollMessageList(scrollHeight: number, viewportHeight: number): boolean {
  return scrollHeight - viewportHeight > 2;
}

// Read geometry again on every correction: reactions, previews and viewport
// resizes can all invalidate the measurements from the opening render.
export function positionOpeningMessageList(
  scroller: Pick<HTMLElement, "scrollHeight" | "clientHeight" | "scrollTop" | "getBoundingClientRect">,
  unreadTarget?: Pick<HTMLElement, "getBoundingClientRect">,
): boolean {
  const unreadTop = unreadTarget
    ? scroller.scrollTop + unreadTarget.getBoundingClientRect().top - scroller.getBoundingClientRect().top
    : undefined;
  const bottom = Math.max(0, scroller.scrollHeight - scroller.clientHeight);
  const target = openingMessageScrollTop(scroller.scrollHeight, scroller.clientHeight, unreadTop);
  // For the live edge, let the browser clamp an overshooting target to its
  // actual maximum. A calculated maximum can already be stale when WebKit
  // lays out a newly inserted reaction/preview during the scroll assignment.
  scroller.scrollTop = target === bottom ? scroller.scrollHeight : target;
  return isAtMessageListBottom(scroller.scrollHeight, scroller.scrollTop, scroller.clientHeight);
}
