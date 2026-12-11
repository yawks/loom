import { EventsOn } from "../../wailsjs/runtime/runtime";
import type { InfiniteData } from "@tanstack/react-query";
import { models } from "../../wailsjs/go/models";
import { useAppStore } from "@/lib/store";
import { useEffect } from "react";
import { useMessageReadStore, reconcilePersistedUnreadMessages } from "@/lib/messageReadStore";
import { GetUnreadMessageLocations } from "../../wailsjs/go/main/App";
import { useQueryClient } from "@tanstack/react-query";
import { useTypingStore } from "@/lib/typingStore";
import { timeToDate } from "@/lib/utils";
import { normalizeReaction } from "@/lib/reactionUtils";
import { addPendingMessage } from "@/lib/pendingMessages";
import { mergeMessageBatch } from "@/lib/messageBatch";

interface ReceiptEvent {
  instanceId: string;
  conversationId: string;
  messageId: string;
  receiptType: "delivery" | "read" | "self_read";
  userId: string;
  timestamp: number;
}

interface ReactionEvent {
  instanceId: string;
  conversationId: string;
  messageId: string;
  userId: string;
  emoji: string;
  added: boolean;
  timestamp: number;
}

interface TypingEvent {
  instanceId: string;
  conversationId: string;
  userId: string;
  userName: string;
  isTyping: boolean;
}

const messageTime = (message: models.Message): number =>
  timeToDate(message.timestamp).getTime();

const activityTime = (timestamp: unknown): number => {
  if (typeof timestamp === "number") {
    return timestamp > 10_000_000_000 ? timestamp : timestamp * 1000;
  }
  return timestamp ? timeToDate(timestamp as string).getTime() : 0;
};

const keepLatestMessage = (
  current: models.Message | null | undefined,
  candidate: models.Message
): models.Message => {
  // Providers may persist protocol/control events that have no user-visible
  // content. They still advance activity timestamps, but must not replace the
  // last displayable message used by the conversation snippet.
  const hasPreview = Boolean(
    candidate.body?.trim() ||
    (candidate.attachments?.trim() && !["[]", "null"].includes(candidate.attachments.trim())) ||
    candidate.callType?.trim()
  );
  if (!hasPreview && current) return current;
  return !current || messageTime(candidate) >= messageTime(current) ? candidate : current;
};

export function useMessageEvents() {
  useEffect(() => {
    void reconcilePersistedUnreadMessages(GetUnreadMessageLocations);
  }, []);
  const queryClient = useQueryClient();
  const selectedContact = useAppStore((state) => state.selectedContact);
  const registerIncomingMessage = useMessageReadStore(
    (state) => state.registerIncomingMessage
  );
  const registerBatchMessages = useMessageReadStore(
    (state) => state.registerBatchMessages
  );
  const markAsReadSilently = useMessageReadStore(
    (state) => state.markAsReadSilently
  );
  const setLastReadTimestamp = useMessageReadStore(
    (state) => state.setLastReadTimestamp
  );
  const removeMessage = useMessageReadStore((state) => state.removeMessage);
  const setTyping = useTypingStore((state) => state.setTyping);
  const setNotTyping = useTypingStore((state) => state.setNotTyping);

  useEffect(() => {
    if (typeof window === "undefined" || !window.runtime) return;

    let isMounted = true;
    let messageTimer: ReturnType<typeof setTimeout> | null = null;
    const pendingMessages: string[] = [];

    const processMessage = (eventJSON: string) => {
      if (!isMounted) return;
      
      try {
        const event: { instanceId: string; message: models.Message; isUpdate?: boolean } = JSON.parse(eventJSON);
        const message = event.message;

        if (!message) {
          console.error("useMessageEvents: Received null message in event", event);
          return;
        }

        const conversationId = message.protocolConvId;

        // A received message means this sender has finished typing. Some providers
        // do not emit (or can drop) the matching "typing stopped" event, which
        // otherwise leaves the header indicator visible until its timeout.
        if (conversationId && !message.isFromMe && message.senderId) {
          setNotTyping(conversationId, message.senderId);
        }

        if (!event.isUpdate || message.isDeleted) registerIncomingMessage(message);

        // Update last message in cache directly for immediate UI update
        // Note: ContactList.tsx handles allLastMessages/Timestamps/activeCalls/allMessageCounts
        // invalidation via its own new-message EventsOn handler with a 300ms debounce.
        // Doing it here too (without debounce) would cause redundant refetches during bulk sync.
        if (conversationId) {
          queryClient.invalidateQueries({ queryKey: ["contact-exchange-stats", conversationId] });
          if (message.threadId && message.threadId !== message.protocolMsgId) {
            const threadKey = ["threads", conversationId, message.threadId];
            // An absent cache may still be loading its full history. Creating it
            // from this single event would briefly render only the new reply.
            if (queryClient.getQueryData(threadKey) === undefined) {
              queryClient.invalidateQueries({ queryKey: threadKey, exact: true });
            } else {
              queryClient.setQueryData<models.Message[]>(threadKey, (current) =>
                current?.some((item) => item.protocolMsgId === message.protocolMsgId)
                  ? current.map((item) => item.protocolMsgId === message.protocolMsgId ? message : item)
                  : [...(current ?? []), message]
              );
            }
            queryClient.invalidateQueries({ queryKey: ["thread-summaries", conversationId] });
          }
          queryClient.setQueryData<Record<string, models.Message | null>>(["allLastMessages"], (old) => ({
            ...(old || {}),
            [conversationId]: keepLatestMessage(old?.[conversationId], message),
          }));
          queryClient.setQueryData<Record<string, any>>(["allLastMessageTimestamps"], (old) => ({
            ...(old || {}),
            [conversationId]: Math.max(
              activityTime(old?.[conversationId]),
              messageTime(message)
            ),
          }));
        }

        // Optimistically inject the message into the messages cache
        const state = { isNewMessage: false };
        if (conversationId) {
          // Register in pending store so any concurrent background refetch also
          // includes this message even if the DB write hasn't committed yet.
          if (!event.isUpdate) addPendingMessage(conversationId, message);
          queryClient.setQueryData<InfiniteData<models.Message[]>>(
            ["messages", conversationId],
            (oldData) => {
              const safeData: InfiniteData<models.Message[]> = oldData && Array.isArray(oldData.pages)
                ? {
                    pages: oldData.pages.map((p) => (Array.isArray(p) ? [...p] : [])),
                    pageParams: Array.isArray(oldData.pageParams) ? [...oldData.pageParams] : [],
                  }
                : { pages: [[]], pageParams: [] };

              const messageId = message.protocolMsgId || "";

              if (message.replacesMessageId || safeData.pages.some(page =>
                page.some(m => m.replacesMessageId === messageId)
              )) {
                state.isNewMessage = !safeData.pages.some(page => page.some(m => m.protocolMsgId === messageId));
                return mergeMessageBatch(safeData, [message]);
              }

              // Check for duplicates
              const existsInCache = messageId && safeData.pages.some(page =>
                page.some(m => m.protocolMsgId === messageId)
              );
              if (existsInCache) {
                // The message is already in the cache. Update in-place (e.g. edited message, enriched attachments)
                // and invalidate so any related queries or DB copy are synchronized.
                safeData.pages = safeData.pages.map(page =>
                  page.map(m => m.protocolMsgId === messageId ? ({ ...m, ...message } as unknown as models.Message) : m)
                );
                queryClient.invalidateQueries({ queryKey: ["messages", conversationId] });
                return safeData;
              }

              // Handle outgoing messages replacing temp placeholders
              if (message.isFromMe) {
                let replacedTemp = false;
                const updatedPages = safeData.pages.map(page =>
                  page.map(m => {
                    if (!replacedTemp && m.isFromMe && m.protocolMsgId?.startsWith("temp-")) {
                      replacedTemp = true;
                      return { ...message, isPending: false, sendFailed: false } as unknown as models.Message;
                    }
                    return m;
                  })
                );
                if (replacedTemp) {
                  safeData.pages = updatedPages;
                  return safeData;
                }
              }

              state.isNewMessage = true;
              if (!safeData.pages[0]) safeData.pages[0] = [];
              safeData.pages[0] = [...safeData.pages[0], message];
              return safeData;
            }
          );

          if (state.isNewMessage) {
            queryClient.invalidateQueries({ queryKey: ["messages", conversationId] });
          }
        }
      } catch (error) {
        console.error("useMessageEvents: Failed to parse message event:", error);
      }
    };

    // Some reconnects replay live events one by one instead of using a history
    // batch. Queue them just like batch events so a burst cannot monopolize the
    // WebKit main thread. A single message still runs on the next task and is
    // therefore effectively immediate to the user.
    const drainMessages = () => {
      messageTimer = null;
      if (!isMounted) return;
      const nextMessage = pendingMessages.shift();
      if (nextMessage !== undefined) processMessage(nextMessage);
      if (pendingMessages.length > 0) {
        messageTimer = setTimeout(drainMessages, 0);
      }
    };

    const unsubscribe = EventsOn("new-message", (eventJSON: string) => {
      if (!isMounted) return;
      pendingMessages.push(eventJSON);
      if (messageTimer === null) {
        messageTimer = setTimeout(drainMessages, 0);
      }
    });
    
    return () => {
      isMounted = false;
      pendingMessages.length = 0;
      if (messageTimer !== null) clearTimeout(messageTimer);
      if (unsubscribe) unsubscribe();
    };
  }, [queryClient, registerIncomingMessage, setNotTyping]);

  // Listen for batch message events (emitted during incremental sync instead of N individual events)
  useEffect(() => {
    if (typeof window === "undefined" || !window.runtime) return;

    let isMounted = true;
    let batchTimer: ReturnType<typeof setTimeout> | null = null;
    let refreshTimer: ReturnType<typeof setTimeout> | null = null;
    const pendingBatches: string[] = [];
    const conversationsToRefresh = new Set<string>();
    let refreshAttentionInbox = false;

    const scheduleBatchRefresh = () => {
      if (refreshTimer !== null) return;
      refreshTimer = setTimeout(() => {
        refreshTimer = null;
        if (!isMounted) return;
        const conversationIds = Array.from(conversationsToRefresh);
        conversationsToRefresh.clear();
        for (const conversationId of conversationIds) {
          queryClient.invalidateQueries({ queryKey: ["contact-exchange-stats", conversationId] });
          queryClient.invalidateQueries({ queryKey: ["messages", conversationId] });
          queryClient.invalidateQueries({ queryKey: ["thread-summaries", conversationId] });
        }
        if (refreshAttentionInbox) {
          refreshAttentionInbox = false;
          queryClient.invalidateQueries({ queryKey: ["highlightedMessages"] });
          queryClient.invalidateQueries({ queryKey: ["highlightedMessageRefs"] });
        }
      }, 250);
    };

    const processBatch = (batchJSON: string) => {
      if (!isMounted) return;
      try {
        const batch: {
          instanceId: string;
          conversationId: string;
          messages: models.Message[];
          isHistorical?: boolean;
          forceRead?: boolean;
          forceUnread?: boolean;
        } = JSON.parse(batchJSON);
        if (!batch.messages?.length) return;

        registerBatchMessages(
          batch.messages,
          batch.isHistorical === true,
          batch.forceRead === true,
          batch.forceUnread === true
        );

        // Incremental synchronization arrives through new-messages-batch, not
        // new-message. Keep both attention-inbox queries in sync so newly
        // highlighted unread messages update the tab badge as well as the list.
        refreshAttentionInbox = true;

        // Update last-message and timestamp caches in one pass per conversation
        const lastMessageByConv: Record<string, models.Message> = {};
        const lastTSByConv: Record<string, number> = {};
        for (const message of batch.messages) {
          const convId = message.protocolConvId;
          if (convId) {
            lastMessageByConv[convId] = keepLatestMessage(lastMessageByConv[convId], message);
            lastTSByConv[convId] = Math.max(lastTSByConv[convId] || 0, messageTime(message));
          }
        }
        const messagesByConversation = new Map<string, models.Message[]>();
        for (const message of batch.messages) {
          if (!message.protocolConvId) continue;
          addPendingMessage(message.protocolConvId, message);
          const messages = messagesByConversation.get(message.protocolConvId) ?? [];
          messages.push(message);
          messagesByConversation.set(message.protocolConvId, messages);
        }
        for (const [convId, messages] of messagesByConversation) {
          // Update loaded timelines immediately; a refetch may race persistence.
          queryClient.setQueryData<InfiniteData<models.Message[]>>(
            ["messages", convId],
            (current) => mergeMessageBatch(current, messages)
          );
        }
        for (const convId of Object.keys(lastMessageByConv)) {
          // Batch events are used by incremental-sync fallbacks when streaming
          // did not deliver an event. Coalesce refreshes so a large sync does
          // not repeatedly refetch the same open conversation while SQLite is
          // persisting adjacent batches.
          conversationsToRefresh.add(convId);
        }
        scheduleBatchRefresh();
        for (const message of batch.messages) {
          if (!message.protocolConvId || !message.threadId || message.threadId === message.protocolMsgId) continue;
          const threadKey = ["threads", message.protocolConvId, message.threadId];
          if (queryClient.getQueryData(threadKey) === undefined) {
            queryClient.invalidateQueries({ queryKey: threadKey, exact: true });
          } else {
            queryClient.setQueryData<models.Message[]>(threadKey, (current) =>
              current?.some((item) => item.protocolMsgId === message.protocolMsgId)
                ? current.map((item) => item.protocolMsgId === message.protocolMsgId ? message : item)
                : [...(current ?? []), message]
            );
          }
        }
        if (batch.messages.some((message) => Boolean(message.callType?.trim()))) {
          queryClient.invalidateQueries({ queryKey: ["allActiveCalls"] });
        }
        queryClient.setQueryData<Record<string, models.Message | null>>(["allLastMessages"], (old) => {
          const updated = { ...(old || {}) };
          for (const [convId, message] of Object.entries(lastMessageByConv)) {
            updated[convId] = keepLatestMessage(updated[convId], message);
          }
          return updated;
        });
        queryClient.setQueryData<Record<string, unknown>>(["allLastMessageTimestamps"], (old) => {
          const updated = { ...(old || {}) };
          for (const [convId, timestamp] of Object.entries(lastTSByConv)) {
            updated[convId] = Math.max(activityTime(updated[convId]), timestamp);
          }
          return updated;
        });
      } catch (error) {
        console.error("useMessageEvents: Failed to parse batch message event:", error);
      }
    };

    // History synchronization can emit hundreds of batches in a short burst.
    // A separate task per batch makes React recompute global unread selectors
    // after every item; draining a small bounded group lets React batch those
    // updates while still yielding regularly to WebKit input and paint.
    const drainBatches = () => {
      batchTimer = null;
      if (!isMounted) return;
      const batchGroup = pendingBatches.splice(0, 8);
      batchGroup.forEach(processBatch);
      if (pendingBatches.length > 0) {
        batchTimer = setTimeout(drainBatches, 0);
      }
    };

    const unsubscribeBatch = EventsOn("new-messages-batch", (batchJSON: string) => {
      if (!isMounted) return;
      pendingBatches.push(batchJSON);
      if (batchTimer === null) {
        batchTimer = setTimeout(drainBatches, 0);
      }
    });

    return () => {
      isMounted = false;
      pendingBatches.length = 0;
      if (batchTimer !== null) clearTimeout(batchTimer);
      if (refreshTimer !== null) clearTimeout(refreshTimer);
      conversationsToRefresh.clear();
      if (unsubscribeBatch) unsubscribeBatch();
    };
  }, [queryClient, registerBatchMessages]);

  // Listen for receipt events (read/delivery confirmations)
  useEffect(() => {
    if (typeof window === "undefined" || !window.runtime) return;
    
    let isMounted = true;
    const unsubscribeReceipt = EventsOn("receipt", (receiptJSON: string) => {
      if (!isMounted) return;
      
      try {
        const receipt: ReceiptEvent = JSON.parse(receiptJSON);
        if (receipt.receiptType === "self_read") {
          // Read on another device — mark locally without sending a receipt back.
          markAsReadSilently(receipt.conversationId, receipt.messageId);
        }

        if (selectedContact) {
          const account = selectedContact.linkedAccounts[0];
          const conversationId =
            account?.conversationId ||
            (account?.providerInstanceId && account?.userId
              ? `${account.providerInstanceId}::${account.userId}`
              : account?.userId);
          if (conversationId) {
            // A receipt may use a conversation alias. The protocol message ID
            // is stable, so update the selected cache when it contains it.
            queryClient.setQueryData<InfiniteData<models.Message[]>>(
              ["messages", conversationId],
              (oldData) => {
                if (!oldData || !oldData.pages) return oldData;
                
                const updatedPages = oldData.pages.map((page) => {
                  if (!Array.isArray(page)) return page;
                  return page.map((msg) => {
                    if (msg.protocolMsgId === receipt.messageId) {
                      const existingReceipt = msg.receipts?.find(
                        (r) => r.userId === receipt.userId && r.receiptType === receipt.receiptType
                      );
                      
                      if (!existingReceipt) {
                        const receiptTimestamp = new Date(receipt.timestamp * 1000);
                        const newReceipt = models.MessageReceipt.createFrom({
                          id: 0,
                          messageId: msg.id,
                          userId: receipt.userId,
                          receiptType: receipt.receiptType,
                          timestamp: receiptTimestamp.toISOString(),
                          createdAt: new Date().toISOString(),
                          updatedAt: new Date().toISOString(),
                        });
                        return models.Message.createFrom({ ...msg, receipts: [...(msg.receipts || []), newReceipt] });
                      } else {
                        const receiptTimestamp = new Date(receipt.timestamp * 1000);
                        const existingTimestamp = new Date(String(existingReceipt.timestamp));
                        if (receiptTimestamp > existingTimestamp) {
                          const updatedReceipts = msg.receipts?.map((r) =>
                            r.userId === receipt.userId && r.receiptType === receipt.receiptType
                              ? models.MessageReceipt.createFrom({ ...r, timestamp: receiptTimestamp.toISOString() })
                              : r
                          );
                          return models.Message.createFrom({ ...msg, receipts: updatedReceipts });
                        }
                      }
                    }
                    return msg;
                  });
                });
                return { ...oldData, pages: updatedPages };
              }
            );
          }
        }
        // Note: Stop invalidating metaContacts here as it's expensive and rarely needed for a receipt
        // Note: Stop invalidating metaContacts here as it's expensive and rarely needed for a reaction
      } catch (error) {
        console.error("useMessageEvents: Failed to parse receipt event:", error);
      }
    });
    
    return () => {
      isMounted = false;
      if (unsubscribeReceipt) unsubscribeReceipt();
    };
  }, [queryClient, markAsReadSilently, selectedContact]);

  // Listen for reaction events
  useEffect(() => {
    if (typeof window === "undefined" || !window.runtime) return;
    
    let isMounted = true;
    const unsubscribeReaction = EventsOn("reaction", (reactionJSON: string) => {
      if (!isMounted) return;
      
      try {
        const reaction: ReactionEvent = JSON.parse(reactionJSON);
        const normalizeEmoji = (emoji: string) => normalizeReaction(emoji, false).canonicalName;
        const normalizedReactionEmoji = normalizeEmoji(reaction.emoji);

        queryClient.setQueriesData<InfiniteData<models.Message[]>>(
          { queryKey: ["messages"] },
          (oldData) => {
            if (!oldData || !oldData.pages) return oldData;

            const updatedPages = oldData.pages.map((page) => {
              if (!Array.isArray(page)) return page;
              return page.map((msg) => {
                if (msg.protocolMsgId === reaction.messageId) {
                  const currentReactions = msg.reactions || [];
                  if (reaction.added) {
                    const exists = currentReactions.some(
                      (r) => r.userId === reaction.userId && normalizeEmoji(r.emoji) === normalizedReactionEmoji
                    );
                    if (!exists) {
                      const reactionTimestamp = new Date(reaction.timestamp * 1000);
                      const newReaction = models.Reaction.createFrom({
                        id: 0,
                        messageId: msg.id,
                        userId: reaction.userId,
                        emoji: reaction.emoji,
                        createdAt: reactionTimestamp.toISOString(),
                        updatedAt: reactionTimestamp.toISOString(),
                      });
                      return models.Message.createFrom({ ...msg, reactions: [...currentReactions, newReaction] });
                    }
                  } else {
                    const filteredReactions = currentReactions.filter(
                      (r) => !(r.userId === reaction.userId && normalizeEmoji(r.emoji) === normalizedReactionEmoji)
                    );
                    return models.Message.createFrom({ ...msg, reactions: filteredReactions });
                  }
                }
                return msg;
              });
            });
            return { ...oldData, pages: updatedPages };
          }
        );
        queryClient.setQueriesData<models.Message[]>(
          { queryKey: ["threads"] },
          (oldData) => {
            if (!Array.isArray(oldData)) return oldData;
            return oldData.map((msg) => {
              if (msg.protocolMsgId !== reaction.messageId) return msg;
              const currentReactions = msg.reactions || [];
              if (reaction.added) {
                const exists = currentReactions.some(
                  (r) => r.userId === reaction.userId && normalizeEmoji(r.emoji) === normalizedReactionEmoji
                );
                if (exists) return msg;
                const reactionTimestamp = new Date(reaction.timestamp * 1000);
                return models.Message.createFrom({
                  ...msg,
                  reactions: [...currentReactions, models.Reaction.createFrom({
                    id: 0,
                    messageId: msg.id,
                    userId: reaction.userId,
                    emoji: reaction.emoji,
                    createdAt: reactionTimestamp.toISOString(),
                    updatedAt: reactionTimestamp.toISOString(),
                  })],
                });
              }
              return models.Message.createFrom({
                ...msg,
                reactions: currentReactions.filter(
                  (r) => !(r.userId === reaction.userId && normalizeEmoji(r.emoji) === normalizedReactionEmoji)
                ),
              });
            });
          }
        );
        if (reaction.added && reaction.conversationId) {
          const reactionTime = reaction.timestamp * 1000;
          queryClient.setQueryData<Record<string, unknown>>(
            ["allLastMessageTimestamps"],
            (old) => ({
              ...(old || {}),
              [reaction.conversationId]: Math.max(
                activityTime(old?.[reaction.conversationId]),
                reactionTime
              ),
            })
          );
        } else {
          // Removing the latest reaction can reveal an older activity date.
          queryClient.invalidateQueries({ queryKey: ["allLastMessageTimestamps"] });
        }
        queryClient.invalidateQueries({ queryKey: ["metaContacts"] });
        if (reaction.conversationId) {
          // Media browsing has a separate cache, including old messages that
          // need not be present in the paginated timeline or an open thread.
          queryClient.invalidateQueries({ queryKey: ["attachment-messages", reaction.conversationId] });
          queryClient.invalidateQueries({ queryKey: ["contact-exchange-stats", reaction.conversationId] });
        }
      } catch (error) {
        console.error("useMessageEvents: Failed to parse reaction event:", error);
      }
    });
    
    return () => {
      isMounted = false;
      if (unsubscribeReaction) unsubscribeReaction();
    };
  }, [queryClient]);

  // Listen for typing events
  useEffect(() => {
    if (typeof window === "undefined" || !window.runtime) return;
    
    let isMounted = true;
    const unsubscribeTyping = EventsOn("typing", async (typingJSON: string) => {
      if (!isMounted) return;
      
      try {
        const typing: TypingEvent = JSON.parse(typingJSON);
        
        if (typing.isTyping) {
          setTyping(typing.conversationId, typing.userId, typing.userName);
        } else {
          setNotTyping(typing.conversationId, typing.userId);
        }
      } catch (error) {
        console.error("useMessageEvents: Failed to parse typing event:", error);
      }
    });
    
    return () => {
      isMounted = false;
      if (unsubscribeTyping) unsubscribeTyping();
    };
  }, [setTyping, setNotTyping]);

  // Listen for message deleted events
  useEffect(() => {
    if (typeof window === "undefined" || !window.runtime) return;

    let isMounted = true;
    const unsubscribeDeleted = EventsOn("message-deleted", (deletedJSON: string) => {
      if (!isMounted) return;
      try {
        const { conversationId, messageId } = JSON.parse(deletedJSON);
        removeMessage(conversationId, messageId);
        queryClient.setQueriesData<InfiniteData<models.Message[]>>(
          { queryKey: ["messages"] },
          (oldData) => {
            if (!oldData || !Array.isArray(oldData.pages)) return oldData;
            return {
              ...oldData,
              pages: oldData.pages.map((page) => {
                if (!Array.isArray(page)) return page;
                return page.filter((msg) => !(msg.protocolMsgId === messageId && msg.protocolConvId === conversationId));
              }),
            };
          }
        );
        queryClient.setQueryData<Record<string, models.Message | null>>(
          ["allLastMessages"],
          (old) => {
            if (!old || old[conversationId]?.protocolMsgId !== messageId) return old;
            return { ...old, [conversationId]: null };
          }
        );
        queryClient.invalidateQueries({ queryKey: ["allLastMessages"] });
        queryClient.invalidateQueries({ queryKey: ["allLastMessageTimestamps"] });
        queryClient.invalidateQueries({ queryKey: ["allMessageCounts"] });
        queryClient.invalidateQueries({ queryKey: ["contact-exchange-stats", conversationId] });
      } catch (error) {
        console.error("useMessageEvents: Failed to parse message-deleted event:", error);
      }
    });

    return () => {
      isMounted = false;
      if (unsubscribeDeleted) unsubscribeDeleted();
    };
  }, [queryClient, removeMessage]);

  // Listen for conversation read status events
  useEffect(() => {
    if (typeof window === "undefined" || !window.runtime) return;
    
    let isMounted = true;
    const unsubscribeReadStatus = EventsOn("conversation-read-status", (readStatusJSON: string) => {
      if (!isMounted) return;
      try {
        const readStatus: { instanceId: string; conversationId: string; lastReadTs: string } = JSON.parse(readStatusJSON);
        if (readStatus.conversationId && readStatus.lastReadTs) {
          setLastReadTimestamp(readStatus.conversationId, readStatus.lastReadTs);
        }
      } catch (error) {
        console.error("useMessageEvents: Failed to parse conversation-read-status event:", error);
      }
    });
    
    return () => {
      isMounted = false;
      if (unsubscribeReadStatus) unsubscribeReadStatus();
    };
  }, [setLastReadTimestamp]);
}
