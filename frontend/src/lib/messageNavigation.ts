// Opening a conversation at its unread boundary is not an explicit message
// search. In particular, an empty/loading recent page is not evidence that a
// requested message belongs to historical context.
export function shouldLoadMessageContext(
  searchTargetId: string | null,
  recentPageCount: number,
  isFetchingRecentMessages: boolean,
  loadedMessageIds: ReadonlyMap<string, number>,
): boolean {
  return searchTargetId !== null && searchTargetId !== "" &&
    recentPageCount > 0 &&
    !isFetchingRecentMessages &&
    !loadedMessageIds.has(searchTargetId);
}
