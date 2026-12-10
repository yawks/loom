import type { InfiniteData, QueryClient } from "@tanstack/react-query";
import type { models } from "../../wailsjs/go/models";

export function confirmThreadMessage(
  current: models.Message[], message: models.Message, temporaryId?: string,
): models.Message[] {
  const messages = current.filter((item) => item.protocolMsgId !== temporaryId);
  return messages.some((item) => item.protocolMsgId === message.protocolMsgId)
    ? messages.map((item) => item.protocolMsgId === message.protocolMsgId ? message : item)
    : [...messages, message];
}

export function updateCachedMessage(
  client: QueryClient,
  conversationId: string,
  messageId: string,
  body: string,
  isEdited: boolean,
) {
  const update = (message: models.Message): models.Message => message.protocolMsgId === messageId
    ? { ...message, body, isEdited } as models.Message
    : message;
  client.setQueryData<InfiniteData<models.Message[]>>(
    ["messages", conversationId],
    (data) => data && { ...data, pages: data.pages.map((page) => page.map(update)) }
  );
  client.setQueriesData<models.Message[]>(
    { queryKey: ["threads", conversationId] },
    (data) => data?.map(update)
  );
}

// A successful vote confirms our selection even when the provider's update
// event is delayed or missed. Keep current aggregates: a newer event may
// already have updated the result while the request was in flight.
export function confirmCachedPollVote(
  client: QueryClient,
  conversationId: string,
  messageId: string,
  optionIds: readonly string[],
) {
  const selected = new Set(optionIds);
  const update = (message: models.Message): models.Message =>
    message.protocolMsgId === messageId && message.poll
      ? {
          ...message,
          poll: {
            ...message.poll,
            options: message.poll.options.map((option) => ({
              ...option,
              selected: selected.has(option.id),
            })),
          },
        } as models.Message
      : message;
  client.setQueryData<InfiniteData<models.Message[]>>(
    ["messages", conversationId],
    (data) => data && { ...data, pages: data.pages.map((page) => page.map(update)) },
  );
  client.setQueriesData<models.Message[]>(
    { queryKey: ["threads", conversationId] },
    (data) => data?.map(update),
  );
}
