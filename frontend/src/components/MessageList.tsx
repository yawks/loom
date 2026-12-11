import {
  AddReaction,
  CancelScheduledMessage,
  DeleteMessage,
  GetCapabilities,
  GetAttachmentMessages,
  GetHighlightedMessageRefs,
  GetMessageContext,
  GetMessagesForConversation,
  GetPinnedMessageContext,
  GetPinnedMessages,
  GetScheduledMessages,
  GetUnreadMessageLocations,
  IsWindowActive,
  PinMessage,
  RemoveReaction,
  UnpinMessage,
} from "../../wailsjs/go/main/App";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { ToastContainer, useToast } from "@/components/ui/toast";
import { Button } from "@/components/ui/button";
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import type { VirtuosoHandle } from "react-virtuoso";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { ChatInput } from "./ChatInput";
import { canReadVisibleMessages } from "@/lib/windowFocus";
import { watchQueryActivity } from "@/lib/queryActivity";
import { EventsOn } from "../../wailsjs/runtime/runtime";
import { FileUploadModal } from "./FileUploadModal";
import { ForwardMessageModal } from "./ForwardMessageModal";
import type { InfiniteData } from "@tanstack/react-query";
import type { MessageHandlers } from "./MessageBubbleItem";
import { MessageBubbleItem } from "./MessageBubbleItem";
import { MessageHeader } from "./MessageHeader";
import { PinnedMessagesPanel } from "./PinnedMessagesPanel";
import { AttachmentsPanel } from "./AttachmentsPanel";
import { MessageIRCItem } from "./MessageIRCItem";
import { CalendarClock, ChevronDown, ChevronUp, Pin, Trash2, UploadCloud } from "lucide-react";
import { cn, timeToDate } from "@/lib/utils";
import { getMessageDomId } from "@/lib/messageUtils";
import { canScrollMessageList, isAtMessageListBottom, positionOpeningMessageList } from "@/lib/messageScroll";
import { shouldLoadMessageContext } from "@/lib/messageNavigation";
import { isLatestMessageVisibleNow, isMessagePartiallyVisible } from "@/lib/messageVisibility";
import { models } from "../../wailsjs/go/models";
import { normalizeReaction, reactionMatches } from "@/lib/reactionUtils";
import { sameUserId } from "@/lib/userIdentity";
import { groupConsecutivePhotoMessages } from "@/lib/photoMessageGroups";


import { useAppStore } from "@/lib/store";
import { usePresenceStore } from "@/lib/presenceStore";
import { useFileUpload } from "@/hooks/useFileUpload";
import { useMessageData } from "@/hooks/useMessageData";
import { useMessageEdit } from "@/hooks/useMessageEdit";
import { latestOwnActivityTimestamp, useMessageReadStore } from "@/lib/messageReadStore";
import { useRenderCount } from "@/hooks/useRenderCount";
import { useTranslation } from "react-i18next";

const FOCUSED_CONVERSATION_READ_DELAY_MS = 1000;
const FOCUS_RETURN_READ_DELAY_MS = 5000;
const UNREAD_SEPARATOR_DURATION_MS = 10000;

export function MessageList({
  selectedConversation,
}: {
  selectedConversation: models.MetaContact;
}) {
  useRenderCount("MessageList", { conversationId: selectedConversation?.id });

  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const { toasts, showToast, closeToast } = useToast();
  const showToastRef = useRef(showToast);
  showToastRef.current = showToast;

  const selectedProviderFilter = useAppStore((state) => state.selectedProviderFilter);
  const messageSearchTargetId = useAppStore((state) => state.messageSearchTargetId);
  const highlightMessageSearchTarget = useAppStore((state) => state.highlightMessageSearchTarget);
  const messageSearchTargetAlign = useAppStore((state) => state.messageSearchTargetAlign);
  const setMessageSearchTargetId = useAppStore((state) => state.setMessageSearchTargetId);
  const unreadNavigationTarget = useAppStore((state) => state.unreadNavigationTarget);
  const setUnreadNavigationTarget = useAppStore((state) => state.setUnreadNavigationTarget);
  const setShowThreads = useAppStore((state) => state.setShowThreads);
  const setSelectedThreadId = useAppStore((state) => state.setSelectedThreadId);

  // When a provider filter is active, prefer the linked account from that provider.
  // Falls back to [0] when no filter is set or the contact has a single account.
  const activeAccount = useMemo(() => {
    const accounts = selectedConversation.linkedAccounts;
    if (selectedProviderFilter && accounts.length > 1) {
      return accounts.find((a) => a.providerInstanceId === selectedProviderFilter) ?? accounts[0];
    }
    return accounts[0];
  }, [selectedConversation.linkedAccounts, selectedProviderFilter]);

  const conversationId =
    activeAccount?.conversationId ||
    (activeAccount?.providerInstanceId && activeAccount?.userId
      ? `${activeAccount.providerInstanceId}::${activeAccount.userId}`
      : activeAccount?.userId) ||
    "";
  const { data: highlightedMessageRefs = [] } = useQuery({
    queryKey: ["highlightedMessageRefs"],
    queryFn: () => GetHighlightedMessageRefs().catch(() => []),
    staleTime: 5000,
  });
  const highlightedMessageIds = useMemo(() => new Set(
    highlightedMessageRefs
      .filter((ref) => ref.conversationId === conversationId)
      .map((ref) => ref.messageId)
  ), [conversationId, highlightedMessageRefs]);

  const providerInstanceId = activeAccount?.providerInstanceId;
  const protocol = activeAccount?.protocol;
  const messageLayout = useAppStore((state) => state.messageLayout);
  const capabilities = useAppStore((state) => state.capabilities);
  const setCapabilities = useAppStore((state) => state.setCapabilities);
  const isGroupFromProvider = !!activeAccount?.isGroup;

  // State
  const virtuosoRef = useRef<VirtuosoHandle>(null);
  const nativeListRef = useRef<HTMLDivElement>(null);
  const pendingAnchorRef = useRef<{ messageId: string; viewportOffset: number } | null>(null);
  const liveEdgeSnapshotRef = useRef<{ conversationId: string; lastMessageId: string } | null>(null);
  const presentedConversationRef = useRef<string>("");
  const scrollInitializedRef = useRef<string>('');
  const scrollCorrectionFrameRef = useRef<number | null>(null);
  // Keep the opening target until the reader navigates deliberately. In
  // particular, a short unread block can grow past the viewport after previews
  // or reactions arrive; being at the bottom initially must not lose it.
  const openingTargetRef = useRef<{
    messageIds: Set<string>;
    unreadMessageId: string | null;
  } | null>(null);
  const atBottomRef = useRef(true);
  const [atBottom, setAtBottom] = useState(true);
  // Whether the list should remain anchored to the bottom while rendered
  // messages change height (images, audio players, link previews, etc.).
  // This is an intent, not a timer: it stays true until the user deliberately
  // moves away from the bottom.
  const isStabilizingRef = useRef(false);
  const [isStabilizing, setIsStabilizing] = useState(false);
  // Native timeline viewport and content anchor state.
  const scrollerElementRef = useRef<HTMLElement | null>(null);
  const scrollerCleanupRef = useRef<(() => void) | null>(null);
  const historyFetchInFlightRef = useRef(false);
  const [hasWindowFocus, setHasWindowFocus] = useState<boolean>(() =>
    typeof document === "undefined" ? true : document.hasFocus()
  );
  // Absolute deadline used only when this conversation was already visible
  // while Loom was in the background. Once it expires, later messages received
  // with Loom focused use the normal short delay.
  const [focusReturnReadDeadline, setFocusReturnReadDeadline] = useState<number>(() =>
    typeof document !== "undefined" && !document.hasFocus()
      ? Date.now() + FOCUS_RETURN_READ_DELAY_MS
      : 0
  );
  const readMarkTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const [visibleLatestMessage, setVisibleLatestMessage] = useState<{
    conversationId: string;
    messageId: string;
    visible: boolean;
  } | null>(null);
  const [separatorDismissed, setSeparatorDismissed] = useState(false);
  const [unreadBoundary, setUnreadBoundary] = useState<{
    conversationId: string;
    firstMessageId: string;
    count: number;
  } | null>(null);
  const [openActionsMessageId, setOpenActionsMessageId] = useState<string | null>(null);
  const [replyingToMessage, setReplyingToMessage] = useState<models.Message | null>(null);
  const [forwardingMessages, setForwardingMessages] = useState<models.Message[]>([]);
  const [forwardModalOpen, setForwardModalOpen] = useState(false);
  const [revealedDeletedMessages, setRevealedDeletedMessages] = useState<Set<string>>(() => new Set());
  const [deleteConfirmOpen, setDeleteConfirmOpen] = useState(false);
  const [messageToDelete, setMessageToDelete] = useState<{ conversationID: string; messageID: string } | null>(null);
  const [showPins, setShowPins] = useState(false);
  const [showAttachments, setShowAttachments] = useState(false);
  const [historicalContext, setHistoricalContext] = useState(false);
  const [pendingPinId, setPendingPinId] = useState<string | null>(null);
  const contextRequestRef = useRef(0);
  const [highlightedTargetRow, setHighlightedTargetRow] = useState<HTMLElement | null>(null);

  useLayoutEffect(() => {
    const root = scrollerElementRef.current;
    if (!highlightedTargetRow || !root) return;
    const observer = new IntersectionObserver((entries) => {
      if (entries.some((entry) => !entry.isIntersecting)) {
        setHighlightedTargetRow((current) => current === highlightedTargetRow ? null : current);
      }
    }, { root });
    observer.observe(highlightedTargetRow);
    return () => observer.disconnect();
  }, [highlightedTargetRow]);

  useEffect(() => {
    setHistoricalContext(false);
    setPendingPinId(null);
    setHighlightedTargetRow(null);
    setShowPins(false);
    setShowAttachments(false);
  }, [conversationId]);

  const readPolicy = useMemo(() => {
    if (!providerInstanceId) {
      return { cursorAuthoritativeForNewMessages: true, ownActivityAdvancesBoundary: false };
    }
    const providerCapabilities = capabilities[providerInstanceId];
    if (!providerCapabilities) return undefined;
    return {
      cursorAuthoritativeForNewMessages: providerCapabilities.readCursorAuthoritativeForNewMessages,
      ownActivityAdvancesBoundary: providerCapabilities.ownActivityAdvancesReadBoundary,
    };
  }, [capabilities, providerInstanceId]);
  const supportsPinMessage = providerInstanceId ? capabilities[providerInstanceId]?.supportsPinMessage ?? false : false;
  const supportsListScheduledMessages = providerInstanceId ? capabilities[providerInstanceId]?.supportsListScheduledMessages ?? false : false;
  const supportsScheduledMessages = providerInstanceId ? capabilities[providerInstanceId]?.supportsScheduledMessages ?? false : false;

  // MessageList can be mounted before ContactList has populated the shared
  // capability cache. Load the active provider here as well so message actions
  // do not temporarily (or permanently, in alternate layouts) hide features.
  useEffect(() => {
    if (!providerInstanceId || capabilities[providerInstanceId]) return;
    GetCapabilities(providerInstanceId)
      .then((providerCapabilities) => setCapabilities(providerInstanceId, providerCapabilities))
      .catch((error) => console.error("Failed to load provider capabilities:", error));
  }, [capabilities, providerInstanceId, setCapabilities]);

  const { data: pinnedMessages = [], isFetching: pinsLoading, refetch: refetchPins } = useQuery({
    queryKey: ["message-pins", conversationId],
    queryFn: () => GetPinnedMessages(conversationId).catch(() => []),
    enabled: Boolean(conversationId && providerInstanceId && capabilities[providerInstanceId]?.supportsListMessagePins),
  });
  const pinnedMessageIds = useMemo(() => new Set(pinnedMessages.map((pin) => pin.protocolMsgId)), [pinnedMessages]);
  const { data: attachmentMessages = [], isFetching: attachmentsLoading, refetch: refetchAttachments } = useQuery({
    queryKey: ["attachment-messages", conversationId],
    queryFn: () => GetAttachmentMessages(conversationId).catch(() => []),
    enabled: Boolean(conversationId && showAttachments),
  });

  const prevScheduledCountRef = useRef<number>(0);
  const { data: rawScheduledMessages } = useQuery({
    queryKey: ["scheduled-messages", conversationId],
    queryFn: () => GetScheduledMessages(conversationId),
    enabled: Boolean(conversationId && supportsListScheduledMessages),
    refetchInterval: 15_000,
    refetchOnWindowFocus: true,
  });
  const scheduledMessages = rawScheduledMessages ?? [];

  // React Query v5 removed onSuccess from useQuery — use useEffect instead.
  // When the scheduled count drops, a message was delivered: refresh the conversation.
  useEffect(() => {
    const next = scheduledMessages.length;
    const prev = prevScheduledCountRef.current;
    prevScheduledCountRef.current = next;
    if (prev > 0 && next < prev) {
      queryClient.invalidateQueries({ queryKey: ["messages", conversationId] });
    }
  }, [scheduledMessages.length, conversationId, queryClient]);

  const [expandedScheduledIds, setExpandedScheduledIds] = useState<Set<string>>(new Set());

  const toggleScheduledExpand = useCallback((id: string) => {
    setExpandedScheduledIds((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }, []);

  const cancelScheduledMutation = useMutation({
    mutationFn: ({ protocolConvId, id }: { protocolConvId: string; id: string }) =>
      CancelScheduledMessage(protocolConvId, id),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["scheduled-messages", conversationId] }),
    onError: (error: unknown) => {
      const msg = error instanceof Error ? error.message : String(error);
      showToast(msg, "error");
    },
  });

  // Hooks
  const composerRef = useRef<HTMLElement | null>(null);
  const focusComposer = useCallback(() => composerRef.current?.focus(), []);

  useEffect(() => {
    const handleFocusMainComposer = () => {
      // The conversation update remounts ChatInput. Wait for that commit before
      // focusing so the thread composer cannot retain focus.
      requestAnimationFrame(() => composerRef.current?.focus());
    };
    window.addEventListener("focus-main-composer", handleFocusMainComposer);
    return () => window.removeEventListener("focus-main-composer", handleFocusMainComposer);
  }, []);

  const {
    messages,
    mainMessages,
    threadsByParent,
    threadReplyCounts,
    threadParticipantsByParent,
    isGroupConversation,
    currentUserId,
    groupParticipants,
    participantNames,
    conversationReadState,
    fetchNextPage,
    hasNextPage,
    isFetchingNextPage,
    isLoading,
    isFetching,
    data,
  } = useMessageData(conversationId, isGroupFromProvider, readPolicy);

  const unreadMessageIds = useMemo(
    () => Object.entries(conversationReadState)
      .filter(([key, isRead]) => !key.startsWith("_") && !isRead)
      .map(([messageId]) => messageId),
    [conversationReadState]
  );
  const markUnreadLocationAsRead = useMessageReadStore((state) => state.markAsReadSilently);
  const { data: unreadMessageLocations = [] } = useQuery<models.UnreadMessageLocation[]>({
    queryKey: ["unread-message-locations", conversationId, unreadMessageIds.join(",")],
    queryFn: async () => (await GetUnreadMessageLocations(conversationId, unreadMessageIds)) ?? [],
    enabled: Boolean(conversationId && unreadMessageIds.length > 0),
  });
  const unreadThreadIds = useMemo(
    () => new Set(unreadMessageLocations.flatMap((location) => !location.isFromMe && location.threadId ? [location.threadId] : [])),
    [unreadMessageLocations]
  );

  useEffect(() => {
    unreadMessageLocations.forEach((location) => {
      if (location.isFromMe && conversationReadState[location.messageId] === false) {
        markUnreadLocationAsRead(conversationId, location.messageId);
      }
    });
  }, [conversationId, conversationReadState, markUnreadLocationAsRead, unreadMessageLocations]);

  const displayedMessageGroups = useMemo(
    () => groupConsecutivePhotoMessages(mainMessages, pinnedMessageIds),
    [mainMessages, pinnedMessageIds]
  );
  const displayIndexByMessageId = useMemo(() => {
    const indexes = new Map<string, number>();
    displayedMessageGroups.forEach((group, index) => {
      group.messages.forEach((message) => indexes.set(getMessageDomId(message), index));
    });
    return indexes;
  }, [displayedMessageGroups]);
  const mainIndexByMessageId = useMemo(() => {
    const indexes = new Map<string, number>();
    mainMessages.forEach((message, index) => indexes.set(getMessageDomId(message), index));
    return indexes;
  }, [mainMessages]);
  const scrollToNativeIndex = useCallback((location: Parameters<VirtuosoHandle["scrollToIndex"]>[0]) => {
    const normalized = typeof location === "number" ? { index: location } : location;
    const node = nativeListRef.current?.querySelector<HTMLElement>(
      `[data-message-group-index="${normalized.index}"]`
    );
    if (!node) return;
    openingTargetRef.current = null;
    isStabilizingRef.current = false;
    setIsStabilizing(false);
    node.scrollIntoView({
      behavior: normalized.behavior === "smooth" ? "smooth" : "auto",
      block: normalized.align === "center" ? "center" : normalized.align === "end" ? "end" : "start",
    });
  }, []);
  useLayoutEffect(() => {
    virtuosoRef.current = {
      scrollToIndex: scrollToNativeIndex,
    } as unknown as VirtuosoHandle;
    return () => {
      virtuosoRef.current = null;
    };
  }, [scrollToNativeIndex]);

  useEffect(() => {
    // Missing from an unloaded/refetching recent page does not mean historical.
    // Let the normal query finish before replacing it with a context window.
    if (!shouldLoadMessageContext(messageSearchTargetId, data?.pages.length ?? 0, isFetching, displayIndexByMessageId)) return;
    if (!messageSearchTargetId) return;
    // Resolve directly instead of walking (and evicting) the entire history.
    // Invalidate stale requests on a new target, conversation change, or return
    // to recent messages so late responses cannot replace the live timeline.
    const request = ++contextRequestRef.current;
    let cancelled = false;
    void queryClient.cancelQueries({ queryKey: ["messages", conversationId], exact: true })
      .then(() => {
        if (cancelled || request !== contextRequestRef.current) return null;
        return GetMessageContext(conversationId, messageSearchTargetId);
      }).then((context) => {
        if (!context || cancelled || request !== contextRequestRef.current) return;
        queryClient.setQueryData<InfiniteData<models.Message[]>>(["messages", conversationId], {
          pages: [context.messages],
          pageParams: [undefined],
        });
        setHistoricalContext(true);
        if (context.targetMessageId !== messageSearchTargetId) {
          setSelectedThreadId(context.targetMessageId);
          setShowThreads(true);
          setMessageSearchTargetId(context.targetMessageId);
        }
      }).catch((error) => {
        if (cancelled || request !== contextRequestRef.current) return;
        setMessageSearchTargetId(null);
        showToastRef.current(String(error), "error");
      });
    return () => { cancelled = true; };
  }, [conversationId, messageSearchTargetId, displayIndexByMessageId, data?.pages.length, isFetching, queryClient, setMessageSearchTargetId, setSelectedThreadId, setShowThreads]);

  const currentUserName = useMemo(() => {
    if (currentUserId && participantNames.get(currentUserId)) return participantNames.get(currentUserId);
    for (const msg of messages) {
      if (
        msg.isFromMe &&
        msg.senderName &&
        msg.senderName !== msg.senderId &&
        !["you", "vous", "me", "moi"].includes(msg.senderName.trim().toLocaleLowerCase())
      ) return msg.senderName;
    }
    return undefined;
  }, [currentUserId, participantNames, messages]);

  const currentUserAvatarUrl = useMemo(() => {
    for (const msg of messages) {
      if (msg.isFromMe && msg.senderAvatarUrl) return msg.senderAvatarUrl;
    }
    return undefined;
  }, [messages]);

  const {
    isDragging,
    isFileUploadModalOpen,
    setIsFileUploadModalOpen,
    pendingFiles,
    setPendingFiles,
    pendingFilePaths,
    setPendingFilePaths,
    uploadState,
    handleDragEnter,
    handleDragLeave,
    handleDragOver,
    handleDrop,
    handleFileUpload,
    handleRetrySend,
    handleDeleteLocalMessage,
  } = useFileUpload(conversationId, showToast);

  const {
    editingMessageId,
    editingText,
    setEditingText,
    editingInputRef,
    handleEditMessage,
    handleSaveEdit,
    handleCancelEdit,
    handleNavigateToEdit,
    handleEditKeyDown,
    handleEditBlur,
  } = useMessageEdit({ messages, conversationId, showToast, t, focusComposer });

  // Store
  const setIsTypingInInput = useAppStore((state) => state.setIsTypingInInput);
  const showThreads = useAppStore((state) => state.showThreads);
  const setSelectedThreadParentMessage = useAppStore((state) => state.setSelectedThreadParentMessage);
  const isTypingInInput = useAppStore((state) => state.isTypingInInput);
  const showConversationDetails = useAppStore((state) => state.showConversationDetails);
  const setShowConversationDetails = useAppStore((state) => state.setShowConversationDetails);
  const setSelectedAvatarUrl = useAppStore((state) => state.setSelectedAvatarUrl);
  const setSelectedContactProfile = useAppStore((state) => state.setSelectedContactProfile);
  const presenceMap = usePresenceStore((state) => state.presenceMap);

  const markMessageAsRead = useMessageReadStore((state) => state.markAsRead);
  const markAsReadSilently = useMessageReadStore((state) => state.markAsReadSilently);

  // Effects
  useEffect(() => { setIsTypingInInput(false); }, [selectedConversation?.id, setIsTypingInInput]);
  useEffect(() => { setRevealedDeletedMessages(new Set()); }, [conversationId]);
  useLayoutEffect(() => {
    setSeparatorDismissed(false);
    setUnreadBoundary(null);
    // Navigating to a conversation while Loom is focused is an intentional
    // read action. Opening/changing it in the background still waits for the
    // long focus-return grace period.
    setFocusReturnReadDeadline(
      typeof document !== "undefined" && !document.hasFocus()
        ? Date.now() + FOCUS_RETURN_READ_DELAY_MS
        : 0
    );
  }, [conversationId]);

  useEffect(() => {
    // Compare against the state rendered by this component, not a fresh DOM
    // reading: focus may have changed between render and effect installation.
    let active = hasWindowFocus;
    const handleFocus = () => {
      setHasWindowFocus(true);
      setFocusReturnReadDeadline(Date.now() + FOCUS_RETURN_READ_DELAY_MS);
    };
    const handleBlur = () => {
      setHasWindowFocus(false);
      setUnreadBoundary(null);
      setSeparatorDismissed(false);
      if (readMarkTimerRef.current) {
        clearTimeout(readMarkTimerRef.current);
        readMarkTimerRef.current = null;
      }
    };
    const stopWatching = watchQueryActivity((nextActive) => {
      if (nextActive === active) return;
      active = nextActive;
      if (active) handleFocus();
      else handleBlur();
    }, EventsOn, IsWindowActive);
    return () => {
      stopWatching();
      if (readMarkTimerRef.current) clearTimeout(readMarkTimerRef.current);
    };
  }, []);

  // A pending read belongs to the previous conversation and must never consume
  // messages after the user navigates elsewhere.
  useEffect(() => {
    if (readMarkTimerRef.current) {
      clearTimeout(readMarkTimerRef.current);
      readMarkTimerRef.current = null;
    }
  }, [conversationId]);

  // Mark conversation as read — only for main messages, not thread replies.
  // Thread reply messages are only marked read when the thread panel is displayed.
  // A deliberate conversation change while Loom is focused consumes visible
  // unread messages quickly. The long grace period is reserved for returning
  // focus to a conversation that was already open in the background.
  // Key the timer by the unread IDs, rather than the message/read-state object
  // identities. Background query refreshes may replace those objects without
  // changing what the user still has to read; restarting the timer on every
  // such refresh can otherwise postpone the receipt indefinitely.
  const unreadMainMessageIdsJSON = JSON.stringify(
    mainMessages
      .map((message) => getMessageDomId(message))
      .filter((msgId) => conversationReadState[msgId] === false)
  );
  const latestMessageId = mainMessages.length > 0
    ? getMessageDomId(mainMessages[mainMessages.length - 1])
    : "";
  const isRecentTimeline = !historicalContext && Boolean(data?.pages.length) &&
    data?.pageParams[0] === undefined;
  const isLatestMessageVisible = isRecentTimeline &&
    visibleLatestMessage?.conversationId === conversationId &&
    visibleLatestMessage.messageId === latestMessageId &&
    visibleLatestMessage.visible;
  const findLatestMessageElement = useCallback(() =>
    nativeListRef.current?.querySelector<HTMLElement>(
      `[data-message-group-index="${displayedMessageGroups.length - 1}"] [data-message-id]`
    ), [displayedMessageGroups.length]);

  useLayoutEffect(() => {
    const root = scrollerElementRef.current;
    // Observe the actual message, not its date/unread header or trailing
    // reactions. The last photo group can represent several main messages.
    const target = findLatestMessageElement();
    if (!isRecentTimeline || !root || !target || !latestMessageId) {
      setVisibleLatestMessage(null);
      return;
    }
    const update = (visible: boolean) => setVisibleLatestMessage((current) =>
      current?.conversationId === conversationId && current.messageId === latestMessageId &&
      current.visible === visible
        ? current
        : { conversationId, messageId: latestMessageId, visible }
    );
    update(isMessagePartiallyVisible(root.getBoundingClientRect(), target.getBoundingClientRect()));
    // Include a positive threshold so touching an edge (zero area) followed by
    // actual visibility also produces a notification.
    const observer = new IntersectionObserver(([entry]) => {
      update(entry.isIntersecting && entry.intersectionRect.width > 0 && entry.intersectionRect.height > 0);
    }, { root, threshold: [0, Number.EPSILON] });
    observer.observe(target);
    return () => {
      observer.disconnect();
    };
    // Re-arm at native focus return too: the viewport can be unchanged and
    // WebKit need not emit a fresh intersection notification on reactivation.
  }, [conversationId, latestMessageId, displayedMessageGroups, isRecentTimeline, isLoading, hasWindowFocus, findLatestMessageElement]);

  useEffect(() => {
    if (!conversationId) return;
    if (!hasWindowFocus || !canReadVisibleMessages()) return;
    // Reading is independent of exact bottom alignment. Any visible part of the
    // newest message counts, even when reactions/previews still extend below.
    // A search/pin context's last row is not the conversation's newest message.
    if (!isRecentTimeline ||
        !isLatestMessageVisibleNow(scrollerElementRef.current, findLatestMessageElement)) return;
    // Only messages already classified as main messages may be consumed here.
    // A new thread reply reaches the read store just before threadsByParent is
    // recomputed; scanning every store entry would mark it read in that gap.
    const unreadMessages = JSON.parse(unreadMainMessageIdsJSON) as string[];
    if (unreadMessages.length === 0) {
      setSeparatorDismissed(true);
      return;
    }

    const markConversationAsReadOnServer = async (convId: string): Promise<void> => {
      return new Promise((resolve, reject) => {
        if (typeof window === "undefined" || !window.go?.main?.App) { reject(new Error("Wails runtime not available")); return; }
        const fn = (window.go.main.App as Record<string, unknown>)["MarkConversationAsRead"] as ((id: string) => Promise<void>) | undefined;
        if (!fn || typeof fn !== "function") { reject(new Error("MarkConversationAsRead not available")); return; }
        fn(convId).then(resolve).catch(reject);
      });
    };

    const remainingFocusReturnDelay = focusReturnReadDeadline - Date.now();
    const readDelay = remainingFocusReturnDelay > 0
      ? remainingFocusReturnDelay
      : FOCUSED_CONVERSATION_READ_DELAY_MS;

    readMarkTimerRef.current = setTimeout(() => {
      readMarkTimerRef.current = null;
      if (!canReadVisibleMessages()) return;
      // Recheck synchronously: a scroll/layout change may have happened before
      // IntersectionObserver delivered its next notification. Resolve the DOM
      // again as a focus-time refresh may have replaced the observed node.
      if (!isLatestMessageVisibleNow(scrollerElementRef.current, findLatestMessageElement)) return;
      // Reading in Loom is a local viewport action and must not remain blocked
      // behind a provider request. Each local update also sends its individual
      // receipt; the conversation-level call is a best-effort remote cursor
      // update for providers that support one.
      unreadMessages.forEach((msgId) => markMessageAsRead(conversationId, msgId));
      setSeparatorDismissed(true);
      void markConversationAsReadOnServer(conversationId).catch((error) => {
        console.error(`Failed to mark conversation ${conversationId} as read:`, error);
      });
    }, readDelay);

    return () => {
      if (readMarkTimerRef.current) {
        clearTimeout(readMarkTimerRef.current);
        readMarkTimerRef.current = null;
      }
    };
  }, [conversationId, latestMessageId, unreadMainMessageIdsJSON, markMessageAsRead, hasWindowFocus, focusReturnReadDeadline, isLatestMessageVisible, isRecentTimeline, findLatestMessageElement]);

  // Older provider versions could persist unsupported wrappers as empty
  // messages. Such a message is deliberately absent from mainMessages, so
  // the normal "mark visible messages as read" effect can never consume it.
  // Clear those orphaned unread entries when the conversation is loaded.
  useEffect(() => {
    if (!conversationId) return;
    messages.forEach((message) => {
      const hasVisibleContent =
        Boolean(message.body?.trim()) ||
        Boolean(message.attachments?.trim()) ||
        Boolean(message.callType?.trim());
      if (hasVisibleContent || message.isFromMe) return;
      const messageId = getMessageDomId(message);
      if (conversationReadState[messageId] === false) {
        markAsReadSilently(conversationId, messageId);
      }
    });
  }, [conversationId, messages, conversationReadState, markAsReadSilently]);

  // Capture the unread boundary whenever the selected conversation contains
  // unread messages, independently from window focus. This layout-phase
  // snapshot happens before the passive effect that marks the conversation as
  // read, and remains visible after the server/read-store update. Restrict the
  // boundary to incoming messages: a provider echo can briefly be classified
  // as incoming before its ownership metadata is enriched.
  useLayoutEffect(() => {
    const ownActivityAt = latestOwnActivityTimestamp(mainMessages, currentUserId);
    const unreadIds = mainMessages
      .filter((message) =>
        !message.isFromMe &&
        (ownActivityAt === undefined || timeToDate(message.timestamp).getTime() > ownActivityAt)
      )
      .map((message) => getMessageDomId(message))
      .filter((messageId) => conversationReadState[messageId] === false);

    setUnreadBoundary((current) => {
      const currentBoundaryMessage = current?.conversationId === conversationId
        ? mainMessages.find((message) => getMessageDomId(message) === current.firstMessageId)
        : undefined;
      const currentBoundaryAt = currentBoundaryMessage
        ? timeToDate(currentBoundaryMessage.timestamp).getTime()
        : undefined;
      const currentWasConsumedByOwnActivity = ownActivityAt !== undefined &&
        currentBoundaryAt !== undefined && currentBoundaryAt <= ownActivityAt;
      const validCurrent = currentBoundaryMessage?.isFromMe || currentWasConsumedByOwnActivity
        ? null
        : current;
      if (unreadIds.length === 0) {
        if (validCurrent?.conversationId !== conversationId) return validCurrent;
        // Keep a genuine incoming boundary after its read state is consumed,
        // but discard a provider echo that was subsequently confirmed as ours.
        return validCurrent;
      }
      if (
        validCurrent?.conversationId === conversationId &&
        validCurrent.firstMessageId === unreadIds[0] &&
        validCurrent.count === unreadIds.length
      ) {
        return validCurrent;
      }
      return {
        conversationId,
        firstMessageId: validCurrent?.conversationId === conversationId
          ? validCurrent.firstMessageId
          : unreadIds[0],
        count: unreadIds.length,
      };
    });
  }, [conversationId, currentUserId, mainMessages, conversationReadState]);

  const firstUnreadMessageId = unreadBoundary?.conversationId === conversationId
    ? unreadBoundary.firstMessageId
    : null;
  const unreadMessageCount = unreadBoundary?.conversationId === conversationId
    ? unreadBoundary.count
    : 0;
  const firstUnreadGroup = firstUnreadMessageId
    ? displayedMessageGroups[displayIndexByMessageId.get(firstUnreadMessageId) ?? -1]
    : undefined;
  const displayedFirstUnreadMessageId = firstUnreadGroup
    ? getMessageDomId(firstUnreadGroup.message)
    : null;

  useEffect(() => {
    if (!hasWindowFocus || !firstUnreadMessageId || separatorDismissed) return;
    const timer = setTimeout(() => setSeparatorDismissed(true), UNREAD_SEPARATOR_DURATION_MS);
    return () => clearTimeout(timer);
  }, [hasWindowFocus, firstUnreadMessageId, separatorDismissed]);

  // Position the native timeline before the first paint.
  useLayoutEffect(() => {
    if (!conversationId) return;

    // Reset the presentation state as soon as the selected conversation
    // changes, even when the intermediate conversation has no messages. This
    // guarantees that returning to an already cached conversation is treated
    // as a fresh opening.
    if (presentedConversationRef.current !== conversationId) {
      presentedConversationRef.current = conversationId;
      scrollInitializedRef.current = "";
      openingTargetRef.current = null;
      pendingAnchorRef.current = null;
      atBottomRef.current = true;
      isStabilizingRef.current = true;
      setAtBottom(true);
      setIsStabilizing(true);
    }

    if (!mainMessages.length) return;
    if (scrollInitializedRef.current === conversationId) return;
    if (!virtuosoRef.current || !scrollerElementRef.current) return;
    scrollInitializedRef.current = conversationId;
    openingTargetRef.current = {
      messageIds: new Set(mainMessages.map(getMessageDomId)),
      unreadMessageId: null,
    };
    const scroller = scrollerElementRef.current;
    positionOpeningMessageList(scroller);
  }, [conversationId, mainMessages.length, displayedMessageGroups.length, isLoading, isFetching]);

  const correctBottomImmediately = useCallback(() => {
    const correct = () => {
      const el = scrollerElementRef.current;
      const opening = openingTargetRef.current;
      if (!el || (!opening && !isStabilizingRef.current)) return;
      const row = opening?.unreadMessageId
        ? Array.from(nativeListRef.current?.querySelectorAll<HTMLElement>("[data-anchor-message-id]") ?? [])
          .find((node) => node.dataset.anchorMessageId === opening.unreadMessageId)
        : undefined;
      // Start at the unread divider, not at the row's date/pin header. Use live
      // geometry: offsetTop is relative to an offset parent, not the viewport.
      const target = row?.querySelector<HTMLElement>("[data-unread-divider]") ??
        row?.querySelector<HTMLElement>("[data-message-id]") ?? row;
      const bottom = positionOpeningMessageList(el, target);
      atBottomRef.current = bottom;
      // Intent must survive a temporarily stale layout/scroll measurement.
      // Only a tall unread block or deliberate navigation releases the bottom.
      const followingBottom = !target || bottom;
      isStabilizingRef.current = followingBottom;
      setAtBottom(bottom);
      setIsStabilizing(followingBottom);
    };
    correct();
    // ResizeObserver/layout effects may run before WebKit has applied all
    // descendant layout changes. Verify again next frame, without starting a
    // perpetual animation loop. The intent check also cancels this on user input.
    if (scrollCorrectionFrameRef.current === null) {
      scrollCorrectionFrameRef.current = requestAnimationFrame(() => {
        scrollCorrectionFrameRef.current = null;
        correct();
      });
    }
  }, []);

  useLayoutEffect(() => {
    const opening = openingTargetRef.current;
    // Read classification and the divider can appear one commit after the
    // messages. Only accept a boundary from the opening snapshot, never a new
    // arrival in an already open conversation.
    if (opening && displayedFirstUnreadMessageId &&
        opening.messageIds.has(displayedFirstUnreadMessageId) &&
        !opening.unreadMessageId) {
      opening.unreadMessageId = displayedFirstUnreadMessageId;
    }
    correctBottomImmediately();
  }, [conversationId, displayedFirstUnreadMessageId, separatorDismissed, isTypingInInput, correctBottomImmediately]);

  // Normal unread navigation is not a search/pin context. Load older pages if
  // necessary, preserving the recent timeline and its opening alignment rules.
  useLayoutEffect(() => {
    const target = unreadNavigationTarget;
    if (!target || target.conversationId !== conversationId || target.threadId) return;
    const groupIndex = displayIndexByMessageId.get(target.messageId);
    if (groupIndex !== undefined) {
      setUnreadBoundary({
        conversationId,
        firstMessageId: target.messageId,
        count: Math.max(1, unreadMessageIds.length),
      });
      const opening = openingTargetRef.current;
      if (opening) {
        const groupId = getMessageDomId(displayedMessageGroups[groupIndex].message);
        opening.messageIds.add(groupId);
        opening.unreadMessageId = groupId;
        correctBottomImmediately();
      }
      setUnreadNavigationTarget(null);
      return;
    }
    if (!hasNextPage && data?.pages.length) {
      setUnreadNavigationTarget(null);
      return;
    }
    if (!data?.pages.length || isFetching || historyFetchInFlightRef.current) return;
    historyFetchInFlightRef.current = true;
    void fetchNextPage().finally(() => { historyFetchInFlightRef.current = false; });
  }, [conversationId, unreadNavigationTarget, displayIndexByMessageId, displayedMessageGroups, unreadMessageIds.length, data?.pages.length, hasNextPage, isFetching, fetchNextPage, setUnreadNavigationTarget, correctBottomImmediately]);

  // Re-anchor to bottom when a pending message is added or confirmed.
  // Keep the live-edge intent through the optimistic→confirmed transition.
  const hasPendingMessage = useMemo(
    () => mainMessages.some((m) => (m as any).isPending),
    [mainMessages]
  );
  const prevHasPendingRef = useRef(false);
  useLayoutEffect(() => {
    const wasPending = prevHasPendingRef.current;
    prevHasPendingRef.current = hasPendingMessage;
    if (wasPending === hasPendingMessage) return;
    if (scrollInitializedRef.current !== conversationId) return;
    const lastIndex = mainMessages.length - 1;
    if (lastIndex < 0) return;
    // Sending a message always means returning to the live edge. Keep that
    // intent through both the optimistic and confirmed render.
    isStabilizingRef.current = true;
    atBottomRef.current = true;
    setIsStabilizing(true);
    setAtBottom(true);
    openingTargetRef.current = null;
    pendingAnchorRef.current = null;
    correctBottomImmediately();
  }, [hasPendingMessage, conversationId, mainMessages.length, correctBottomImmediately]);

  const saveVisibleAnchor = useCallback(() => {
    const scroller = scrollerElementRef.current;
    const list = nativeListRef.current;
    if (!scroller || !list || isStabilizingRef.current) return;
    const viewportTop = scroller.getBoundingClientRect().top;
    const nodes = list.querySelectorAll<HTMLElement>("[data-message-group-index]");
    for (const node of nodes) {
      const rect = node.getBoundingClientRect();
      if (rect.bottom <= viewportTop) continue;
      const messageId = node.dataset.anchorMessageId;
      if (messageId) {
        pendingAnchorRef.current = { messageId, viewportOffset: rect.top - viewportTop };
      }
      break;
    }
  }, []);

  const restoreVisibleAnchor = useCallback(() => {
    const anchor = pendingAnchorRef.current;
    const scroller = scrollerElementRef.current;
    if (!anchor || !scroller || isStabilizingRef.current) return;
    const groupIndex = displayIndexByMessageId.get(anchor.messageId);
    if (groupIndex === undefined) return;
    const node = nativeListRef.current?.querySelector<HTMLElement>(
      `[data-message-group-index="${groupIndex}"]`
    );
    if (!node) return;
    const currentOffset = node.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
    scroller.scrollTop += currentOffset - anchor.viewportOffset;
  }, [displayIndexByMessageId]);

  const setScrollerElement = useCallback((ref: HTMLElement | Window | null) => {
    scrollerCleanupRef.current?.();
    scrollerCleanupRef.current = null;
    const el = ref instanceof HTMLElement ? ref : null;
    scrollerElementRef.current = el;
    if (!el) return;

    // The scroller can mount after the message data effect has run (notably
    // when replacing the loading state). Honour the opening/send live-edge
    // intent as soon as the actual viewport exists.
    if (openingTargetRef.current || isStabilizingRef.current) correctBottomImmediately();

    const stopFollowingBottom = () => {
      // Wheel/touch/key input does not imply a scroll. For a short conversation
      // no scroll event will fire to repair a false "away from bottom" state.
      // Keep the opening anchor too: a late preview may still make it overflow.
      if (!canScrollMessageList(el.scrollHeight, el.clientHeight)) {
        atBottomRef.current = true;
        isStabilizingRef.current = true;
        setAtBottom(true);
        setIsStabilizing(true);
        return;
      }
      openingTargetRef.current = null;
      // Record the user's intent immediately, before the browser dispatches
      // the resulting scroll event. An incoming message can otherwise land
      // between wheel/touch input and scroll and incorrectly pull the user
      // back to the live edge.
      atBottomRef.current = false;
      isStabilizingRef.current = false;
      setAtBottom(false);
      setIsStabilizing(false);
    };
    const handleWheel = (event: WheelEvent) => {
      if (event.deltaY < 0) stopFollowingBottom();
      else if (event.deltaY > 0) openingTargetRef.current = null;
    };
    const handleKeyDown = (event: KeyboardEvent) => {
      if (["ArrowUp", "PageUp", "Home"].includes(event.key)) stopFollowingBottom();
      else if (["ArrowDown", "PageDown", "End", " "].includes(event.key)) openingTargetRef.current = null;
    };
    const handlePointerDown = (event: PointerEvent) => {
      // Pointer events whose target is the scroller itself are scrollbar
      // interactions. Clicking a message, link, or reaction must not unpin it.
      if (event.target === el) stopFollowingBottom();
    };
    const handlePointerUp = () => {
      // Clicking empty timeline space to focus the app also targets the
      // scroller. If no scrollbar movement occurred, restore the live edge;
      // otherwise this click leaves read receipts blocked indefinitely.
      if (!isAtMessageListBottom(el.scrollHeight, el.scrollTop, el.clientHeight)) return;
      atBottomRef.current = true;
      isStabilizingRef.current = true;
      setAtBottom(true);
      setIsStabilizing(true);
    };
    const resizeObserver = new ResizeObserver(() => {
      if (openingTargetRef.current || isStabilizingRef.current) correctBottomImmediately();
      else restoreVisibleAnchor();
    });
    resizeObserver.observe(el);
    const observeFrame = requestAnimationFrame(() => {
      const itemList = nativeListRef.current;
      if (itemList) {
        resizeObserver.observe(itemList);
        // Individual rows can redistribute height without changing the list's
        // total height (notably when the viewport is not full yet).
        itemList.querySelectorAll("[data-message-group-index]").forEach((row) => resizeObserver.observe(row));
      }
    });

    el.addEventListener("wheel", handleWheel, { passive: true });
    el.addEventListener("touchmove", stopFollowingBottom, { passive: true });
    el.addEventListener("pointerdown", handlePointerDown, { passive: true });
    window.addEventListener("pointerup", handlePointerUp, { passive: true });
    el.addEventListener("keydown", handleKeyDown);

    scrollerCleanupRef.current = () => {
      cancelAnimationFrame(observeFrame);
      resizeObserver.disconnect();
      el.removeEventListener("wheel", handleWheel);
      el.removeEventListener("touchmove", stopFollowingBottom);
      el.removeEventListener("pointerdown", handlePointerDown);
      window.removeEventListener("pointerup", handlePointerUp);
      el.removeEventListener("keydown", handleKeyDown);
    };
  }, [correctBottomImmediately, restoreVisibleAnchor, saveVisibleAnchor]);

  useEffect(() => () => {
    scrollerCleanupRef.current?.();
    if (scrollCorrectionFrameRef.current !== null) cancelAnimationFrame(scrollCorrectionFrameRef.current);
  }, []);

  useLayoutEffect(() => {
    const previous = liveEdgeSnapshotRef.current;
    const isSameConversation = previous?.conversationId === conversationId;
    const liveEdgeChanged = Boolean(
      isSameConversation &&
      previous?.lastMessageId &&
      latestMessageId &&
      previous.lastMessageId !== latestMessageId
    );
    const wasFollowingLiveEdge = atBottomRef.current && isStabilizingRef.current;

    liveEdgeSnapshotRef.current = { conversationId, lastMessageId: latestMessageId };

    // A prepend leaves the last message unchanged. A changed last message is a
    // genuine live-edge update: follow it only if the user was already at the
    // bottom before React committed the new message.
    if (!liveEdgeChanged || !wasFollowingLiveEdge) return;
    pendingAnchorRef.current = null;
    isStabilizingRef.current = true;
    atBottomRef.current = true;
    setIsStabilizing(true);
    setAtBottom(true);
    correctBottomImmediately();
  }, [conversationId, latestMessageId, correctBottomImmediately]);

  useLayoutEffect(() => {
    if (openingTargetRef.current || isStabilizingRef.current) correctBottomImmediately();
    else restoreVisibleAnchor();
  }, [displayedMessageGroups, correctBottomImmediately, restoreVisibleAnchor]);

  // Release live-edge following before scrolling, or the scroll handler
  // immediately pulls the viewport back to the latest message.
  useLayoutEffect(() => {
    const pinId = historicalContext ? pendingPinId : null;
    const messageId = pinId ?? messageSearchTargetId;
    if (!messageId) return;
    const index = displayIndexByMessageId.get(messageId);
    if (index === undefined) return;
    const row = nativeListRef.current?.querySelector<HTMLElement>(`[data-message-group-index="${index}"]`);
    const scroller = scrollerElementRef.current;
    if (!row || !scroller) return;
    openingTargetRef.current = null;
    isStabilizingRef.current = false;
    atBottomRef.current = false;
    setIsStabilizing(false);
    setAtBottom(false);
    row.scrollIntoView({ block: pinId ? "center" : messageSearchTargetAlign, behavior: "instant" });
    // A short conversation may not scroll at all. Derive read/button state
    // from the resulting viewport instead of waiting for a scroll event that
    // will never fire in that case.
    const bottom = isAtMessageListBottom(scroller.scrollHeight, scroller.scrollTop, scroller.clientHeight);
    atBottomRef.current = bottom;
    isStabilizingRef.current = bottom;
    setAtBottom(bottom);
    setIsStabilizing(bottom);
    setHighlightedTargetRow(!pinId && highlightMessageSearchTarget ? row : null);
    pendingAnchorRef.current = {
      messageId,
      viewportOffset: row.getBoundingClientRect().top - scroller.getBoundingClientRect().top,
    };
    if (pinId) setPendingPinId(null);
    else setMessageSearchTargetId(null);
  }, [pendingPinId, historicalContext, messageSearchTargetId, messageSearchTargetAlign, highlightMessageSearchTarget, setMessageSearchTargetId, displayIndexByMessageId, isLoading, isFetching]);

  // Handlers
  const handleStartReached = useCallback(() => {
    if (!hasNextPage || isFetchingNextPage || historyFetchInFlightRef.current) return;
    saveVisibleAnchor();
    historyFetchInFlightRef.current = true;
    void fetchNextPage().finally(() => {
      historyFetchInFlightRef.current = false;
    });
  }, [hasNextPage, isFetchingNextPage, fetchNextPage, saveVisibleAnchor]);

  const handleNativeScroll = useCallback(() => {
    const el = scrollerElementRef.current;
    if (!el) return;
    // A growing preview can fire scroll before ResizeObserver runs. Only an
    // explicit user gesture cancels bottom-following; layout changes must not.
    if (openingTargetRef.current || isStabilizingRef.current) correctBottomImmediately();
    const isNowAtBottom = isAtMessageListBottom(el.scrollHeight, el.scrollTop, el.clientHeight);
    atBottomRef.current = isNowAtBottom;
    setAtBottom(isNowAtBottom);
    if (isNowAtBottom) {
      isStabilizingRef.current = true;
      setIsStabilizing(true);
    } else {
      // A programmatic correction can still be settling. Do not interpret that
      // intermediate scroll event as the reader leaving the live edge.
      if (!openingTargetRef.current) saveVisibleAnchor();
    }
    if (el.scrollTop <= el.clientHeight) handleStartReached();
  }, [correctBottomImmediately, handleStartReached, saveVisibleAnchor]);

  const handleToggleThreads = () => {
    setShowPins(false);
    setShowAttachments(false);
    setShowConversationDetails(false);
    if (showThreads) {
      setSelectedThreadId(null);
      setShowThreads(false);
    } else {
      setShowThreads(true);
    }
  };

  const handleToggleDetails = () => {
    setShowPins(false);
    setShowAttachments(false);
    setSelectedThreadId(null);
    setShowThreads(false);
    setShowConversationDetails(!showConversationDetails);
  };

  const handleToggleAttachments = () => {
    const next = !showAttachments;
    setShowPins(false);
    setSelectedThreadId(null);
    setShowThreads(false);
    setShowConversationDetails(false);
    setShowAttachments(next);
    if (next) void refetchAttachments();
  };

  const handleAvatarClick = useCallback((avatarUrl: string | undefined, displayName?: string) => {
    const urlToShow = avatarUrl || (displayName ? `https://api.dicebear.com/7.x/initials/svg?seed=${encodeURIComponent(displayName)}` : null);
    if (urlToShow) setSelectedAvatarUrl(urlToShow);
  }, [setSelectedAvatarUrl]);
  const handleContactAvatarClick = useCallback((message: models.Message, displayName: string) => {
    const accountStatus = selectedConversation.linkedAccounts.find(
      (account) => account.status && account.status !== "offline"
    )?.status;
    setSelectedContactProfile({
      conversationId,
      userId: message.senderId,
      displayName,
      avatarUrl: message.senderAvatarUrl,
      status: message.isFromMe
        ? ""
        : accountStatus || (presenceMap[message.senderId] ? "online" : "offline"),
      isSelf: message.isFromMe,
    });
  }, [conversationId, presenceMap, selectedConversation.linkedAccounts, setSelectedContactProfile]);

  const toggleDeletedMessage = useCallback((messageId: string) => {
    setRevealedDeletedMessages((prev) => {
      const next = new Set(prev);
      if (next.has(messageId)) next.delete(messageId); else next.add(messageId);
      return next;
    });
  }, []);

  const handleDeleteClick = useCallback((message: models.Message) => {
    setMessageToDelete({ conversationID: conversationId, messageID: message.protocolMsgId || getMessageDomId(message) });
    setDeleteConfirmOpen(true);
  }, [conversationId]);

  const handleReplyClick = useCallback((message: models.Message) => {
    setReplyingToMessage(message);
    focusComposer();
  }, [focusComposer]);

  const handleForwardClick = useCallback((message: models.Message, groupedMessages?: models.Message[]) => {
    setForwardingMessages(groupedMessages?.length ? groupedMessages : [message]);
    setForwardModalOpen(true);
  }, []);

  const handlePinClick = useCallback(async (message: models.Message) => {
    if (!supportsPinMessage) return;
    const messageID = message.protocolMsgId || getMessageDomId(message);
    try {
      if (pinnedMessageIds.has(messageID)) {
        await UnpinMessage(conversationId, messageID);
        showToast(t("message_unpinned"), "success");
      } else {
        const pin = await PinMessage(conversationId, messageID);
        showToast(t(pin.scope === "personal" ? "message_pinned_personal" : "message_pinned_shared"), "success");
      }
      await refetchPins();
    } catch (error) {
      console.error("Failed to update message pin:", error);
      showToast(String(error), "error");
    }
  }, [conversationId, pinnedMessageIds, refetchPins, showToast, supportsPinMessage, t]);

  const openPinnedMessage = useCallback(async (pin: models.MessagePin) => {
    const request = ++contextRequestRef.current;
    try {
      const context = await GetPinnedMessageContext(conversationId, pin.protocolMsgId);
      if (request !== contextRequestRef.current || presentedConversationRef.current !== conversationId) return;
      queryClient.setQueryData<InfiniteData<models.Message[]>>(["messages", conversationId], {
        pages: [context.messages],
        pageParams: [undefined],
      });
      setHistoricalContext(true);
      setShowPins(false);
      setPendingPinId(pin.protocolMsgId);
    } catch (error) {
      if (request === contextRequestRef.current) showToast(String(error), "error");
    }
  }, [conversationId, queryClient, showToast]);

  const openAttachmentMessage = useCallback(async (message: models.Message) => {
    const request = ++contextRequestRef.current;
    try {
      const context = await GetMessageContext(conversationId, message.protocolMsgId);
      if (request !== contextRequestRef.current || presentedConversationRef.current !== conversationId) return;
      queryClient.setQueryData<InfiniteData<models.Message[]>>(["messages", conversationId], {
        pages: [context.messages],
        pageParams: [undefined],
      });
      setHistoricalContext(true);
      setShowAttachments(false);
      setPendingPinId(context.targetMessageId);
      if (message.threadId && message.threadId !== message.protocolMsgId) {
        setSelectedThreadId(context.targetMessageId);
        setShowThreads(true);
      }
    } catch (error) {
      if (request === contextRequestRef.current) showToast(String(error), "error");
    }
  }, [conversationId, queryClient, setSelectedThreadId, setShowThreads, showToast]);

  const closeHistoricalContext = useCallback(async () => {
    const request = ++contextRequestRef.current;
    openingTargetRef.current = null;
    setMessageSearchTargetId(null);
    setPendingPinId(null);
    pendingAnchorRef.current = null;
    setHighlightedTargetRow(null);
    try {
      await queryClient.cancelQueries({ queryKey: ["messages", conversationId], exact: true });
      const recent = await GetMessagesForConversation(conversationId);
      if (request !== contextRequestRef.current || presentedConversationRef.current !== conversationId) return;
      isStabilizingRef.current = true;
      atBottomRef.current = true;
      setIsStabilizing(true);
      setAtBottom(true);
      setHistoricalContext(false);
      queryClient.setQueryData<InfiniteData<models.Message[]>>(["messages", conversationId], {
        pages: [recent ?? []],
        pageParams: [undefined],
      });
      correctBottomImmediately();
    } catch (error) {
      if (request === contextRequestRef.current) showToast(String(error), "error");
    }
  }, [conversationId, queryClient, setMessageSearchTargetId, correctBottomImmediately, showToast]);

  const handleConfirmDelete = useCallback(async () => {
    if (!messageToDelete || typeof DeleteMessage !== "function") return;
    const { conversationID, messageID } = messageToDelete;
    try {
      await DeleteMessage(conversationID, messageID);
      setDeleteConfirmOpen(false);
      setMessageToDelete(null);
      queryClient.invalidateQueries({ queryKey: ["messages", conversationID] });
      queryClient.refetchQueries({ queryKey: ["messages", conversationID] });
    } catch (error) {
      console.error("Failed to delete message:", error);
      showToast(t("delete_failed"), "error");
    }
  }, [messageToDelete, queryClient, showToast, t]);

  const handleReaction = useCallback(async (message: models.Message, emoji: string) => {
    const protocolMsgId = message.protocolMsgId || getMessageDomId(message);
    const messageReactions = message.reactions || [];
    const nativeEmojiReactions = providerInstanceId
      ? capabilities[providerInstanceId]?.nativeEmojiReactions ?? false
      : false;
    const { apiEmoji, canonicalName, storedEmoji } = normalizeReaction(emoji, nativeEmojiReactions);

    const hasReaction = messageReactions.some((r) => {
      return reactionMatches(r.emoji, canonicalName) && sameUserId(r.userId, currentUserId);
    });

    // Without a canonical self ID, wait for the backend event instead of
    // inserting an anonymous optimistic author that would render as "?".
    if (currentUserId) queryClient.setQueryData<InfiniteData<models.Message[]>>(
      ["messages", conversationId],
      (oldData) => {
        if (!oldData) return oldData;
        return {
          ...oldData,
          pages: oldData.pages.map((page) =>
            page.map((msg) => {
              if (msg.protocolMsgId !== protocolMsgId && getMessageDomId(msg) !== protocolMsgId) return msg;
              const updatedReactions = hasReaction
                ? (msg.reactions || []).filter((r) => {
                    return !(reactionMatches(r.emoji, canonicalName) && sameUserId(r.userId, currentUserId));
                  })
                : [...(msg.reactions || []), models.Reaction.createFrom({ id: 0, messageId: msg.id, userId: currentUserId, emoji: storedEmoji, createdAt: new Date(), updatedAt: new Date() })];
              return models.Message.createFrom({ ...msg, reactions: updatedReactions });
            })
          ),
        };
      }
    );

    try {
      if (hasReaction) await RemoveReaction(conversationId, protocolMsgId, apiEmoji);
      else await AddReaction(conversationId, protocolMsgId, apiEmoji);
    } catch (error) {
      console.error("Failed to handle reaction:", error);
      showToast(t("error"), "error");
      queryClient.invalidateQueries({ queryKey: ["messages", conversationId] });
      queryClient.refetchQueries({ queryKey: ["messages", conversationId] });
    } finally {
      void queryClient.invalidateQueries({ queryKey: ["attachment-messages", conversationId] });
    }
  }, [capabilities, conversationId, currentUserId, providerInstanceId, queryClient, t, showToast]);


  const handlers: MessageHandlers = useMemo(() => ({
    onToggleDeletedMessage: toggleDeletedMessage,
    onEditMessage: handleEditMessage,
    onDeleteClick: handleDeleteClick,
    onReplyClick: handleReplyClick,
    onForwardClick: handleForwardClick,
    onPinClick: handlePinClick,
    isMessagePinned: (message: models.Message) => pinnedMessageIds.has(message.protocolMsgId || getMessageDomId(message)),
    onReaction: handleReaction,
    onRetrySend: handleRetrySend,
    onDeleteLocalMessage: handleDeleteLocalMessage,
    onSaveEdit: handleSaveEdit,
    onCancelEdit: handleCancelEdit,
    onThreadClick: (parentMsgId: string, message: models.Message) => { setSelectedThreadId(parentMsgId); setShowThreads(true); setSelectedThreadParentMessage(message); },
    onAvatarClick: handleAvatarClick,
    onContactAvatarClick: handleContactAvatarClick,
    onNavigateToEdit: handleNavigateToEdit,
    onEditKeyDown: handleEditKeyDown,
    onEditBlur: handleEditBlur,
    editingInputRef,
    setOpenActionsMessageId,
    showToast,
  }), [toggleDeletedMessage, handleEditMessage, handleDeleteClick, handleReplyClick, handleForwardClick, handlePinClick, pinnedMessageIds, handleReaction, handleRetrySend, handleDeleteLocalMessage, handleSaveEdit, handleCancelEdit, handleAvatarClick, handleContactAvatarClick, handleNavigateToEdit, handleEditKeyDown, handleEditBlur, setSelectedThreadId, setShowThreads, showToast]);

  const commonItemProps = {
    mainMessages,
    conversationId,
    providerInstanceId,
    protocol,
    isGroupConversation,
    conversationReadState,
    firstUnreadMessageId: displayedFirstUnreadMessageId,
    unreadMessageCount,
    isTypingInInput,
    separatorDismissed,
    revealedDeletedMessages,
    editingMessageId,
    editingText,
    setEditingText,
    openActionsMessageId,
    currentUserId,
    groupParticipants,
    participantNames,
    threadsByParent,
    threadReplyCounts,
    threadParticipantsByParent,
    unreadThreadIds,
    highlightedMessageIds,
    virtuosoRef,
    handlers,
  };

  return (
    <>
      <ToastContainer toasts={toasts} onClose={closeToast} />
      <div
        className={cn("relative flex flex-col h-full overflow-hidden transition-colors", isDragging && "bg-muted/50")}
        onDragEnter={handleDragEnter}
        onDragLeave={handleDragLeave}
        onDragOver={handleDragOver}
        onDrop={handleDrop}
      >
        {isDragging && (
          <div className="pointer-events-none absolute inset-3 z-50 flex items-center justify-center rounded-xl border-2 border-dashed border-primary bg-background/85 backdrop-blur-sm">
            <div className="flex flex-col items-center gap-3 rounded-xl px-8 py-6 text-center text-primary">
              <UploadCloud className="h-10 w-10" />
              <p className="text-sm font-semibold">{t("drop_files_to_upload")}</p>
            </div>
          </div>
        )}
        <MessageHeader
          metaContactId={selectedConversation.id}
          displayName={selectedConversation.displayName}
          avatarUrl={selectedConversation.avatarUrl}
          conversationId={conversationId}
          contactUserId={messages.find((message) => !message.isFromMe && message.senderId)?.senderId}
          linkedAccounts={selectedConversation.linkedAccounts}
          activeAccount={activeAccount}
          onToggleThreads={handleToggleThreads}
          onToggleDetails={handleToggleDetails}
          onTogglePins={() => {
            setShowAttachments(false);
            setSelectedThreadId(null);
            setShowThreads(false);
            setShowConversationDetails(false);
            void refetchPins();
            setShowPins((value) => !value);
          }}
          onToggleAttachments={handleToggleAttachments}
          pinCount={pinnedMessages.length}
        />
        {historicalContext && (
          <div className="z-20 flex items-center justify-between border-b bg-muted px-4 py-2 text-sm">
            <span>{t("historical_message_context")}</span>
            <Button variant="outline" size="sm" onClick={closeHistoricalContext}>{t("back_to_recent_messages")}</Button>
          </div>
        )}
        {(isLoading || (isFetching && (!data?.pages || data.pages.length === 0 || messages.length === 0))) ? (
          <div className="flex-1 flex items-center justify-center bg-background">
            <div className="flex flex-col items-center gap-4">
              <div className="relative">
                <svg
                  className="w-16 h-16 text-primary"
                  fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"
                  viewBox="0 0 24 24"
                  style={{ animation: "shimmer 2s ease-in-out infinite", filter: "drop-shadow(0 0 8px currentColor)" }}
                >
                  <path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"></path>
                  <polyline points="7 10 12 15 17 10"></polyline>
                  <line x1="12" y1="15" x2="12" y2="3"></line>
                </svg>
              </div>
              <p className="text-muted-foreground text-sm" style={{ animation: "shimmer 2s ease-in-out infinite" }}>
                {t("fetching_messages")}
              </p>
            </div>
          </div>
        ) : (
          <div className={cn("message-list__scroll-wrapper relative flex-1 min-h-0 transition-opacity duration-200", showThreads && "opacity-20")}>
          <div
            key={conversationId}
            ref={setScrollerElement}
            onScroll={handleNativeScroll}
            className="message-list__native-scroller relative z-0 isolate h-full overflow-y-auto scroll-area bg-background"
            style={{ overflowAnchor: "none" }}
          >
            <div
              ref={nativeListRef}
              className="message-list__native-items flex min-h-full flex-col justify-end py-4"
            >
              {displayedMessageGroups.map((group, groupIndex) => {
                const message = group.message;
                const messageId = getMessageDomId(message);
                const pinned = pinnedMessageIds.has(messageId);
                return (
                  <div
                    key={messageId}
                    data-message-group-index={groupIndex}
                    data-anchor-message-id={messageId}
                    className={cn("message-list__native-item overflow-x-clip px-4", (pinned || highlightedTargetRow?.dataset.anchorMessageId === messageId) && "mx-4 my-1 rounded-md border-s-2 border-primary/70 bg-primary/10 py-1")}
                  >
                    {pinned && (
                      <div className="flex items-center gap-1.5 text-xs font-medium text-primary">
                        <Pin className="h-3.5 w-3.5" aria-hidden="true" />
                        {t("pinned_message")}
                      </div>
                    )}
                    {messageLayout === "bubble" ? (
                      <MessageBubbleItem
                        message={message}
                        index={mainIndexByMessageId.get(messageId) ?? 0}
                        photoGroupMessages={group.messages}
                        displayIndexByMessageId={displayIndexByMessageId}
                        editingInputRef={editingInputRef}
                        {...commonItemProps}
                      />
                    ) : (
                      <MessageIRCItem
                        message={message}
                        index={mainIndexByMessageId.get(messageId) ?? 0}
                        photoGroupMessages={group.messages}
                        displayIndexByMessageId={displayIndexByMessageId}
                        messageLayout={messageLayout}
                        {...commonItemProps}
                      />
                    )}
                  </div>
                );
              })}
              {scheduledMessages.length > 0 && (
                <div className="message-list__scheduled-section mx-4 mb-2 mt-4 space-y-2">
                  {scheduledMessages.map((msg) => {
                    const scheduledDate = new Date(msg.scheduledAt as unknown as string);
                    const dateLabel = scheduledDate.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
                    const isExpanded = expandedScheduledIds.has(msg.id);
                    return (
                      <div key={msg.id} className="message-list__scheduled-item rounded-lg border border-dashed border-muted-foreground/40 bg-muted/30 px-3 py-2">
                        <div className="flex items-start gap-3">
                          <CalendarClock className="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" />
                          <button
                            type="button"
                            className="message-list__scheduled-item__body min-w-0 flex-1 text-left"
                            onClick={() => toggleScheduledExpand(msg.id)}
                          >
                            <p className={cn("text-sm", !isExpanded && "line-clamp-2")}>{msg.body}</p>
                            <p className="mt-0.5 text-xs text-muted-foreground">{t("scheduled_message_badge", { date: dateLabel })}</p>
                          </button>
                          <div className="flex shrink-0 items-center gap-0.5">
                            <button
                              type="button"
                              title={isExpanded ? t("collapse") : t("expand")}
                              className="rounded p-1 text-muted-foreground hover:bg-muted"
                              onClick={() => toggleScheduledExpand(msg.id)}
                            >
                              {isExpanded
                                ? <ChevronUp className="h-3.5 w-3.5" />
                                : <ChevronDown className="h-3.5 w-3.5" />}
                            </button>
                            {supportsScheduledMessages && (
                              <button
                                type="button"
                                title={t("cancel_scheduled_message")}
                                className="rounded p-1 text-muted-foreground hover:bg-muted hover:text-destructive"
                                onClick={(e) => {
                                  e.stopPropagation();
                                  cancelScheduledMutation.mutate({ protocolConvId: msg.protocolConvId, id: msg.id });
                                }}
                              >
                                <Trash2 className="h-3.5 w-3.5" />
                              </button>
                            )}
                          </div>
                        </div>
                      </div>
                    );
                  })}
                </div>
              )}
              <div className="message-list__native-footer h-4" />
            </div>
          </div>
          {isFetchingNextPage && (
            <div className="message-list__history-loader pointer-events-none absolute left-1/2 top-3 z-10 -translate-x-1/2 rounded-full border bg-background/90 px-3 py-1.5 shadow-sm backdrop-blur">
              <div className="flex items-center gap-2">
                <div className="h-4 w-4 rounded-full border-2 border-primary border-t-transparent animate-spin" />
                <span className="text-sm text-muted-foreground">{t("loading")}</span>
              </div>
            </div>
          )}
          {!atBottom && !isStabilizing && (
            <button
              className="message-list__scroll-to-bottom absolute bottom-4 right-4 z-10 flex h-9 w-9 items-center justify-center rounded-full bg-primary text-primary-foreground shadow-md transition-opacity hover:opacity-90"
              title={t("scroll_to_bottom")}
              onClick={() => {
                if (historicalContext || messageSearchTargetId || data?.pageParams[0] !== undefined) {
                  void closeHistoricalContext();
                  return;
                }
                openingTargetRef.current = null;
                pendingAnchorRef.current = null;
                isStabilizingRef.current = true;
                setIsStabilizing(true);
                correctBottomImmediately();
                atBottomRef.current = true;
                setAtBottom(true);
              }}
            >
              <ChevronDown className="h-5 w-5" />
            </button>
          )}
          </div>
        )}
        <div className="shrink-0">
          <ChatInput
            key={`main-${conversationId}`}
            onFileUploadRequest={(files, filePaths) => {
              setPendingFiles(files);
              setPendingFilePaths(filePaths || []);
              setIsFileUploadModalOpen(true);
            }}
            replyingToMessage={replyingToMessage}
            onCancelReply={() => setReplyingToMessage(null)}
            onNavigateToEdit={handleNavigateToEdit}
            onTextareaMount={(textarea) => { composerRef.current = textarea; }}
            currentUserName={currentUserName}
            currentUserAvatarUrl={currentUserAvatarUrl}
            onHeightChange={correctBottomImmediately}
          />
        </div>
        <FileUploadModal
          open={isFileUploadModalOpen}
          onOpenChange={setIsFileUploadModalOpen}
          files={pendingFiles}
          filePaths={pendingFilePaths.length > 0 ? pendingFilePaths : undefined}
          uploadState={uploadState}
          onConfirm={handleFileUpload}
          onUploadComplete={focusComposer}
        />
        <AlertDialog open={deleteConfirmOpen} onOpenChange={setDeleteConfirmOpen}>
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>{t("delete_message_title")}</AlertDialogTitle>
              <AlertDialogDescription>{t("delete_message_description")}</AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel onClick={() => setDeleteConfirmOpen(false)}>{t("cancel")}</AlertDialogCancel>
              <AlertDialogAction onClick={handleConfirmDelete} className="bg-destructive text-destructive-foreground hover:bg-destructive/90">
                {t("delete_message")}
              </AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
        <ForwardMessageModal
          open={forwardModalOpen}
          onOpenChange={setForwardModalOpen}
          messages={forwardingMessages}
          providerInstanceId={providerInstanceId}
        />
        {showPins && (
          <PinnedMessagesPanel
            pins={pinnedMessages}
            loading={pinsLoading}
            onClose={() => setShowPins(false)}
            onOpen={openPinnedMessage}
            onUnpin={async (pin) => {
              try { await UnpinMessage(conversationId, pin.protocolMsgId); await refetchPins(); showToast(t("message_unpinned"), "success"); }
              catch (error) { showToast(String(error), "error"); }
            }}
          />
        )}
        {showAttachments && (
          <AttachmentsPanel
            messages={attachmentMessages}
            loading={attachmentsLoading}
            onClose={() => setShowAttachments(false)}
            onOpenMessage={openAttachmentMessage}
            messageHandlers={handlers}
            providerInstanceId={providerInstanceId}
            protocol={protocol}
            currentUserId={currentUserId}
            participantNames={participantNames}
            isGroupConversation={isGroupConversation}
          />
        )}
      </div>
    </>
  );
}
