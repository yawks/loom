import { ArrowDownAZ, BadgeAlert, BellOff, Calendar, ChartNoAxesCombined, Check, Clock, Inbox, MessageSquarePlus, Phone, Search, UserPlus, X } from "lucide-react";
import { Avatar, AvatarFallback, AvatarImage } from "@/components/ui/avatar";
import { AcceptConversationInvitation, DeclineConversationInvitation, GetAllActiveCalls, GetAllMessageCounts, GetCapabilities, GetConfiguredProviders, GetHighlightedMessageRefs, GetUnreadMessageLocations, ListConversationInvitations } from "../../wailsjs/go/main/App";
import { useEffect, useMemo, useRef, useState } from "react";
import { useQuery, useQueryClient, useSuspenseQuery } from "@tanstack/react-query";

import { Button } from "@/components/ui/button";
import { Emoji } from "./Emoji";
import { EventsOn } from "../../wailsjs/runtime/runtime";
import { MessageText } from "./MessageText";
import { ProtocolIcon } from "./ProtocolIcon";
import { NewConversationModal } from "./NewConversationModal";
import { CommunicationStatsDialog } from "./CommunicationStatsDialog";
import { HighlightedMessagesInbox } from "./HighlightedMessagesInbox";
import { cn, timeToDate } from "@/lib/utils";
import { getContactStatusEmoji } from "@/lib/statusEmoji";
import type { models } from "../../wailsjs/go/models";
import { useAppStore } from "@/lib/store";
import { useMessageReadStore } from "@/lib/messageReadStore";
import { usePresenceStore } from "@/lib/presenceStore";
import { useSortedContacts } from "@/hooks/useSortedContacts";
import { useTranslation } from "react-i18next";
import { useTypingStore } from "@/lib/typingStore";
import { TypingIndicator } from "./TypingIndicator";
import { addUnreadCount, countUnreadMessages, emptyUnreadBadgeCounts, formatUnreadCount } from "@/lib/unreadBadgeCounts";
import { formatConversationTimestamp, getFirstAttachmentFileName } from "@/lib/messageUtils";
import { Virtuoso } from "react-virtuoso";
import { ToastContainer, useToast } from "@/components/ui/toast";
import { useTrackReactionActivities } from "@/hooks/useReactionActivities";
import { fetchMetaContacts } from "@/lib/metaContacts";

export function ContactList({ onOpenSearch }: { onOpenSearch: () => void }) {
  useTrackReactionActivities();
  const { t, i18n } = useTranslation();
  const queryClient = useQueryClient();
  const { toasts, showToast, closeToast } = useToast();
  const selectedContact = useAppStore((state) => state.selectedContact);
  const setSelectedContact = useAppStore((state) => state.setSelectedContact);
  const markAsReadSilently = useMessageReadStore((state) => state.markAsReadSilently);
  const setMessageSearchTargetId = useAppStore((state) => state.setMessageSearchTargetId);
  const setUnreadNavigationTarget = useAppStore((state) => state.setUnreadNavigationTarget);
  const setShowThreads = useAppStore((state) => state.setShowThreads);
  const setSelectedThreadId = useAppStore((state) => state.setSelectedThreadId);
  const setSelectedThreadParentMessage = useAppStore((state) => state.setSelectedThreadParentMessage);
  const conversationOpenRequestRef = useRef(0);
  const setMetaContacts = useAppStore((state) => state.setMetaContacts);
  const setCapabilities = useAppStore((state) => state.setCapabilities);
  const sortBy = useAppStore((state) => state.contactSortBy);
  const setSortBy = useAppStore((state) => state.setContactSortBy);
  const [hasInitializedSort, setHasInitializedSort] = useState(false);

  // Check if this is the first provider configuration (no messages yet)
  // If so, default to alphabetical sorting
  const { data: configuredProviders = [] } = useQuery({
    queryKey: ["configuredProviders"],
    queryFn: async () => {
      try {
        return await GetConfiguredProviders();
      } catch (error) {
        console.error("Failed to fetch configured providers:", error);
        return [];
      }
    },
  });
  const { data: invitationData } = useQuery({
    queryKey: ["conversationInvitations"],
    queryFn: ListConversationInvitations,
    refetchInterval: 30_000,
    refetchOnWindowFocus: true,
  });
  // Older/running backends can serialize a nil Go slice as null. Keep the UI
  // safe during rolling upgrades as well as when there are no invitations.
  const invitations = invitationData ?? [];
  const [invitationAction, setInvitationAction] = useState<string | null>(null);
  const handleInvitation = async (conversationId: string, accept: boolean) => {
    setInvitationAction(conversationId);
    try {
      await (accept ? AcceptConversationInvitation(conversationId) : DeclineConversationInvitation(conversationId));
      // The remote sync endpoint can briefly return its pre-action snapshot.
      // Remove the completed invitation locally; periodic polling remains the
      // authority and will reconcile any genuinely pending invitations.
      queryClient.setQueryData<models.ConversationInvitation[]>(
        ["conversationInvitations"],
        (current) => (current ?? []).filter((invitation) => invitation.conversationId !== conversationId),
      );
      if (accept) await queryClient.invalidateQueries({ queryKey: ["metaContacts"] });
      showToast(t(accept ? "invitations.accepted" : "invitations.declined"), "success");
    } catch (error) {
      console.error("Failed to handle conversation invitation:", error);
      showToast(`${t("invitations.action_error")}: ${String(error)}`, "error");
    } finally {
      setInvitationAction(null);
    }
  };

  // Use object directly - Zustand handles object reactivity better than Map
  // Use a selector that returns a serialized version to ensure reactivity
  const presenceMap = usePresenceStore((state) => {
    const map = state.presenceMap;
    //console.log(`[ContactList] Store selector called, presenceMap keys:`, Object.keys(map));
    // Return the object directly - Zustand will detect changes via shallow comparison
    return map;
  });
  const { data: contacts } = useSuspenseQuery<models.MetaContact[], Error>({
    queryKey: ["metaContacts"],
    queryFn: fetchMetaContacts,
    // Always refetch on mount to catch status updates that fired before this
    // component's useEffect listeners were installed.
    refetchOnMount: "always",
    staleTime: 0,
  });
  const typingByConversation = useTypingStore((state) => state.typingByConversation);

  // Track sync status to gray out/hide empty conversations
  const [syncStatus, setSyncStatus] = useState<"syncing" | "completed" | null>(null);
  const [isNewConversationModalOpen, setIsNewConversationModalOpen] = useState(false);
  const [isStatsOpen, setIsStatsOpen] = useState(false);

  // Listen for sync status events
  useEffect(() => {
    const unsubscribe = EventsOn("sync-status", (statusJSON: string) => {
      try {
        const rawStatus: Record<string, any> = JSON.parse(statusJSON);
        const status = (rawStatus.Status || rawStatus.status || null) as string;

        if (status === "completed") {
          setSyncStatus("completed");
          // Trigger a full refresh when sync completes to ensure perfect sorting and counts
          queryClient.invalidateQueries({ queryKey: ["allLastMessages"] });
          queryClient.invalidateQueries({ queryKey: ["allLastMessageTimestamps"] });
          queryClient.invalidateQueries({ queryKey: ["allMessageCounts"] });
          queryClient.invalidateQueries({ queryKey: ["highlightedMessages"] });
          queryClient.invalidateQueries({ queryKey: ["highlightedMessageRefs"] });
          queryClient.invalidateQueries({ queryKey: ["metaContacts"] });
        } else if (status === "fetching_contacts" || status === "fetching_history" || status === "fetching_avatars") {
          setSyncStatus("syncing");
        }
      } catch (error) {
        console.error("Failed to parse sync status in ContactList:", error);
      }
    });

    return () => {
      if (unsubscribe) {
        unsubscribe();
      }
    };
  }, []);

  // Listen for contact refresh events
  // Use a ref to debounce to avoid high-frequency refetches during mass sync
  const refreshTimeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(() => {
    const unsubscribe = EventsOn("contacts-refresh", () => {
      if (refreshTimeoutRef.current) {
        clearTimeout(refreshTimeoutRef.current);
      }

      refreshTimeoutRef.current = setTimeout(() => {
        // Contact metadata refreshes do not change message summaries. Message
        // events have their own invalidation path; coupling both paths turns
        // avatar, presence and directory updates into full-history scans.
        queryClient.invalidateQueries({ queryKey: ["metaContacts"] });
      }, 500); // 500ms debounce
    });

    return () => {
      if (refreshTimeoutRef.current) {
        clearTimeout(refreshTimeoutRef.current);
      }
      if (unsubscribe) {
        unsubscribe();
      }
    };
  }, [queryClient, refreshTimeoutRef]);

  // Listen for contact status change events
  const contactStatusRefreshTimeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(() => {
    const unsubscribe = EventsOn("contact-status", (statusJSON: string) => {
      try {
        JSON.parse(statusJSON) as {
          userId: string;
          status: string;
          statusEmoji?: string;
          statusText?: string;
        };

        // A contact synchronization can emit a status event for every contact.
        // Collapse the burst into one refresh after it settles. Invalidating an
        // active query already schedules its refetch, so a separate refetch call
        // would duplicate the work.
        if (contactStatusRefreshTimeoutRef.current) {
          clearTimeout(contactStatusRefreshTimeoutRef.current);
        }
        contactStatusRefreshTimeoutRef.current = setTimeout(() => {
          contactStatusRefreshTimeoutRef.current = null;
          queryClient.invalidateQueries({ queryKey: ["metaContacts"] });
        }, 500);
      } catch (error) {
        console.error("Failed to parse contact-status event:", error, statusJSON);
      }
    });

    return () => {
      if (contactStatusRefreshTimeoutRef.current) {
        clearTimeout(contactStatusRefreshTimeoutRef.current);
      }
      if (unsubscribe) {
        unsubscribe();
      }
    };
  }, [queryClient]);

  // Also listen for new messages to update active call badges and previews/sorting
  useEffect(() => {
    const unsubscribe = EventsOn("new-message", () => {
      if (refreshTimeoutRef.current) {
        clearTimeout(refreshTimeoutRef.current);
      }

      refreshTimeoutRef.current = setTimeout(() => {
        // Invalidate active calls queries when a new message arrives
        // This ensures the badge disappears immediately when CallTerminate updates the message
        queryClient.invalidateQueries({ queryKey: ["allActiveCalls"] });

        // Invalidate last message queries to update sorting and previews
        queryClient.invalidateQueries({ queryKey: ["allLastMessages"] });
        queryClient.invalidateQueries({ queryKey: ["allLastMessageTimestamps"] });
        queryClient.invalidateQueries({ queryKey: ["allMessageCounts"] });
        queryClient.invalidateQueries({ queryKey: ["highlightedMessages"] });
        queryClient.invalidateQueries({ queryKey: ["highlightedMessageRefs"] });

        // Optionally refetch contacts if names/avatars might have changed (though usually just messages)
        // queryClient.invalidateQueries({ queryKey: ["metaContacts"] });
      }, 300); // 300ms debounce
    });

    return () => {
      if (refreshTimeoutRef.current) {
        clearTimeout(refreshTimeoutRef.current);
      }
      if (unsubscribe) {
        unsubscribe();
      }
    };
  }, [queryClient, refreshTimeoutRef]);

  // Update metaContacts in store
  useEffect(() => {
    setMetaContacts(contacts);
  }, [contacts, setMetaContacts]);

  // Use shared hook for sorted contacts
  const { sortedContacts: sortedContactsBase, lastMessages, areLastMessagesFetched, reactionActivities } = useSortedContacts(sortBy);

  // Safety net: ensure all last messages are registered in the message read store
  const registerBatchMessages = useMessageReadStore((state) => state.registerBatchMessages);
  const registerIncomingMessage = useMessageReadStore((state) => state.registerIncomingMessage);
  const lastPreviewMessageIdsRef = useRef<Record<string, string>>({});
  const hasHydratedPreviewMessagesRef = useRef(false);
  useEffect(() => {
    if (!areLastMessagesFetched) return;
    const messages = Object.values(lastMessages).filter(
      (message): message is models.Message => message !== null
    );
    const nextIds: Record<string, string> = {};
    messages.forEach((message) => {
      if (message.protocolConvId && message.protocolMsgId) {
        nextIds[message.protocolConvId] = message.protocolMsgId;
      }
    });

    if (!hasHydratedPreviewMessagesRef.current) {
      // Only the first contact-list snapshot is historical. It represents the
      // state that existed before this renderer installed its event listeners.
      registerBatchMessages(messages, true);
      hasHydratedPreviewMessagesRef.current = true;
    } else {
      // A later preview ID is newly observed activity. Register it through the
      // live path so a missed/reordered Wails event cannot silently turn an
      // incoming message into read history.
      messages.forEach((message) => {
        const conversationId = message.protocolConvId;
        const messageId = message.protocolMsgId;
        if (
          conversationId &&
          messageId &&
          lastPreviewMessageIdsRef.current[conversationId] !== messageId
        ) {
          registerIncomingMessage(message);
        }
      });
    }

    lastPreviewMessageIdsRef.current = nextIds;
  }, [areLastMessagesFetched, lastMessages, registerBatchMessages, registerIncomingMessage]);

  // Filter contacts by selected provider
  const selectedProviderFilter = useAppStore((state) => state.selectedProviderFilter);
  const sortedContacts = useMemo(() => {
    if (!selectedProviderFilter) {
      return sortedContactsBase;
    }
    const filtered = sortedContactsBase.filter((contact) => {
      const hasMatchingAccount = (contact.linkedAccounts ?? []).some(
        (account) => account.providerInstanceId === selectedProviderFilter
      );
      return hasMatchingAccount;
    });
    return filtered;
  }, [sortedContactsBase, selectedProviderFilter]);

  const readStateByConversation = useMessageReadStore(
    (state) => state.readByConversation
  );
  const badgeUntrackedConversationIds = useAppStore(
    (state) => state.badgeUntrackedConversationIds
  );

  const accountConversationId = (account: models.LinkedAccount) =>
    account.conversationId ||
    (account.providerInstanceId && account.userId
      ? `${account.providerInstanceId}::${account.userId}`
      : account.userId) ||
    "";
  const accountUnreadConversationId = (account: models.LinkedAccount) =>
    account.conversationId ?? "";

  const unreadCountsByConversation = useMemo(() => {
    const counts: Record<string, number> = {};
    const visited = new Set<string>();
    sortedContacts.forEach((contact) => {
      const accounts = selectedProviderFilter
        ? contact.linkedAccounts.filter(
            (account) => account.providerInstanceId === selectedProviderFilter
          )
        : contact.linkedAccounts;
      accounts.forEach((account) => {
        const conversationId = accountUnreadConversationId(account);
        if (!conversationId || visited.has(conversationId)) return;
        visited.add(conversationId);
        counts[conversationId] = countUnreadMessages(
          readStateByConversation[conversationId]
        ) + (reactionActivities[conversationId]?.unreadCount ?? 0);
      });
    });
    return counts;
  }, [readStateByConversation, selectedProviderFilter, sortedContacts, reactionActivities]);

  const unreadBadgeCounts = useMemo(() => {
    const counts = emptyUnreadBadgeCounts();
    Object.entries(unreadCountsByConversation).forEach(([conversationId, unread]) => {
      addUnreadCount(counts, unread, !badgeUntrackedConversationIds[conversationId]);
    });
    return counts;
  }, [badgeUntrackedConversationIds, unreadCountsByConversation]);

  const { data: highlightedMessageRefs = [] } = useQuery({
    queryKey: ["highlightedMessageRefs"],
    queryFn: () => GetHighlightedMessageRefs().catch(() => []),
    staleTime: 5000,
  });
  const highlightedUnreadCount = useMemo(() => highlightedMessageRefs.filter((ref) =>
    readStateByConversation[ref.conversationId]?.[ref.messageId] === false
  ).length, [highlightedMessageRefs, readStateByConversation]);

  // Detect active incoming calls (not terminated) for all conversations in one query
  // This is much more efficient than making individual queries for each conversation
  const { data: allActiveCalls = {} } = useQuery<Record<string, boolean>, Error>({
    queryKey: ["allActiveCalls"],
        queryFn: async () => {
          try {
        const activeCalls = await GetAllActiveCalls();
        return activeCalls || {};
          } catch (error) {
        console.error("Error fetching all active calls:", error);
        return {};
          }
        },
        staleTime: 5000, // Cache for 5 seconds (more frequent updates for active calls)
        placeholderData: (previousData) => previousData,
  });

  const hasActiveCallByConversation = useMemo(() => {
    return allActiveCalls;
  }, [allActiveCalls]);

  // Get message counts for all conversations in a single query
  // This is much more efficient than making individual queries for each conversation
  const { data: allMessageCounts = {}, isPending: allMessageCountsIsPending } = useQuery<Record<string, number>, Error>({
    queryKey: ["allMessageCounts"],
        queryFn: async () => {
          try {
        const counts = await GetAllMessageCounts();
        return counts || {};
          } catch (error) {
        console.error("Error fetching all message counts:", error);
        return {};
          }
        },
        staleTime: 30000, // Cache for 30 seconds
        placeholderData: (previousData) => previousData,
  });

  const messageCountByConversation = useMemo(() => {
    const counts: Record<string, number> = {};
    sortedContacts.forEach((contact) => {
      const accounts = selectedProviderFilter
        ? contact.linkedAccounts.filter(
            (account) => account.providerInstanceId === selectedProviderFilter
          )
        : contact.linkedAccounts;
      accounts.forEach((account) => {
        const conversationId = accountConversationId(account);
        if (conversationId) counts[conversationId] = allMessageCounts[conversationId] ?? 0;
      });
    });
    return counts;
  }, [sortedContacts, allMessageCounts, selectedProviderFilter]);

  // Initialize sort order based on whether there are messages
  // If no messages and providers are configured, default to alphabetical
  // IMPORTANT: wait for allMessageCounts to finish loading before deciding —
  // an empty {} during loading would incorrectly switch the tab to alphabetical,
  // disabling the allLastMessageTimestamps query and emptying the "recent" tab.
  useEffect(() => {
    if (configuredProviders.length === 0) return;
    configuredProviders.forEach((provider) => {
      const id = provider.instanceId;
      if (!id) return;
      GetCapabilities(id)
        .then((caps) => setCapabilities(id, caps))
        .catch(() => {});
    });
  }, [configuredProviders, setCapabilities]);

  useEffect(() => {
    if (hasInitializedSort || contacts.length === 0 || allMessageCountsIsPending) {
      return;
    }

    // Check if any contact has messages
    const hasMessages = Object.values(allMessageCounts).some((count) => count > 0);

    // If no messages and providers are configured, default to alphabetical
    if (!hasMessages && configuredProviders.length > 0 && sortBy === "last_message") {
      setSortBy("alphabetical");
    }

    setHasInitializedSort(true);
  }, [contacts.length, allMessageCounts, allMessageCountsIsPending, configuredProviders.length, hasInitializedSort, sortBy]);

  // Filter contacts based on sort option
  // For "unread", only show conversations with unread messages
  const filteredContacts = useMemo(() => {
    if (sortBy === "unread") {
      return sortedContacts.filter((contact) => {
        const accounts = selectedProviderFilter
          ? contact.linkedAccounts.filter(
              (account) => account.providerInstanceId === selectedProviderFilter
            )
          : contact.linkedAccounts;
        return accounts.some(
          (account) =>
            (unreadCountsByConversation[accountUnreadConversationId(account)] ?? 0) > 0
        );
      });
    }
    // For other sort options, show all
    return sortedContacts;
  }, [sortedContacts, sortBy, unreadCountsByConversation]);

  return (
    <div className="contact-list flex flex-col h-full bg-sidebar text-sidebar-foreground">
      <ToastContainer toasts={toasts} onClose={closeToast} />
      <div className="contact-list__header px-3 pt-3 pb-2 border-b border-sidebar-border space-y-2">
        <div className="flex items-center justify-between">
          <h2 className="contact-list__title text-base font-semibold text-sidebar-foreground">{t("conversations")}</h2>
          <div className="contact-list__header-actions flex items-center gap-1">
            <Button
              variant="ghost"
              size="icon"
              className="contact-list__search-button h-7 w-7 rounded-md shrink-0 hover:bg-sidebar-hover text-sidebar-muted-foreground hover:text-sidebar-foreground"
              onClick={onOpenSearch}
              title={t("search_placeholder")}
            >
              <Search className="h-3.5 w-3.5" />
            </Button>
            <Button
              variant="ghost"
              size="icon"
              className="contact-list__stats-button h-7 w-7 rounded-md shrink-0 hover:bg-sidebar-hover text-sidebar-muted-foreground hover:text-sidebar-foreground"
              onClick={() => setIsStatsOpen(true)}
              title={t("stats.title")}
            >
              <ChartNoAxesCombined className="h-3.5 w-3.5" />
            </Button>
            <Button
              variant="ghost"
              size="icon"
              className="contact-list__new-conversation-button h-7 w-7 rounded-md shrink-0 hover:bg-sidebar-hover text-sidebar-muted-foreground hover:text-sidebar-foreground"
              onClick={() => setIsNewConversationModalOpen(true)}
              title={t("new_conversation")}
            >
              <MessageSquarePlus className="h-3.5 w-3.5" />
            </Button>
          </div>
        </div>
        {/* Sort tabs — icon only */}
        <div className="contact-list__sort-tabs flex gap-0.5 rounded-lg bg-muted p-0.5">
          <button
            className={cn(
              "contact-list__sort-tab flex-1 h-6 flex items-center justify-center rounded-md text-xs transition-colors",
              sortBy === "alphabetical"
                ? "bg-background text-primary shadow-sm"
                : "text-sidebar-muted-foreground hover:bg-sidebar-hover hover:text-sidebar-foreground"
            )}
            onClick={() => setSortBy("alphabetical")}
            title={t("alphabetical") || "Alphabetical"}
          >
            <ArrowDownAZ className="h-3.5 w-3.5" />
          </button>
          <button
            className={cn(
              "contact-list__sort-tab flex-1 h-6 flex items-center justify-center rounded-md text-xs transition-colors",
              sortBy === "last_message"
                ? "bg-background text-primary shadow-sm"
                : "text-sidebar-muted-foreground hover:bg-sidebar-hover hover:text-sidebar-foreground"
            )}
            onClick={() => setSortBy("last_message")}
            title={t("recent") || "Recent"}
          >
            <Clock className="h-3.5 w-3.5" />
          </button>
          <button
            className={cn(
              "contact-list__sort-tab flex-1 h-6 flex items-center justify-center rounded-md text-xs transition-colors relative",
              sortBy === "unread"
                ? "bg-background text-primary shadow-sm"
                : "text-sidebar-muted-foreground hover:bg-sidebar-hover hover:text-sidebar-foreground"
            )}
            onClick={() => setSortBy("unread")}
            title={t("unread") || "Unread"}
          >
            <Inbox className="h-3.5 w-3.5" />
            <span className="absolute -right-1 -top-1 flex flex-col items-end gap-0.5 pointer-events-none">
              {unreadBadgeCounts.tracked > 0 && (
                <span
                  className="h-3.5 min-w-3.5 rounded-full bg-primary px-0.5 text-center text-[9px] font-bold leading-3.5 text-primary-foreground"
                  aria-label={t("tracked_unread_badge_aria", { count: unreadBadgeCounts.tracked })}
                >
                  {formatUnreadCount(unreadBadgeCounts.tracked)}
                </span>
              )}
              {unreadBadgeCounts.untracked > 0 && (
                <span
                  className="h-3.5 min-w-3.5 rounded-full bg-muted-foreground/35 px-0.5 text-center text-[9px] font-bold leading-3.5 text-foreground"
                  aria-label={t("untracked_unread_badge_aria", { count: unreadBadgeCounts.untracked })}
                >
                  {formatUnreadCount(unreadBadgeCounts.untracked)}
                </span>
              )}
            </span>
          </button>
          <button
            className={cn(
              "contact-list__sort-tab relative flex-1 h-6 flex items-center justify-center rounded-md text-xs transition-colors",
              sortBy === "highlighted"
                ? "bg-background text-primary shadow-sm"
                : "text-sidebar-muted-foreground hover:bg-sidebar-hover hover:text-sidebar-foreground"
            )}
            onClick={() => setSortBy("highlighted")}
            title={t("watchlist")}
          >
            <BadgeAlert className="h-3.5 w-3.5" />
            {highlightedUnreadCount > 0 && (
              <span
                className="absolute -right-1 -top-1 h-3.5 min-w-3.5 rounded-full bg-amber-500 px-0.5 text-center text-[9px] font-bold leading-3.5 text-white"
                aria-label={t("watchlist_unread_badge_aria", { count: highlightedUnreadCount })}
              >
                {formatUnreadCount(highlightedUnreadCount)}
              </span>
            )}
          </button>
        </div>
      </div>
      {invitations.length > 0 && (
        <div className="border-b border-sidebar-border px-2 py-2 space-y-1" aria-label={t("invitations.title")}>
          <div className="flex items-center gap-1.5 px-1 text-xs font-medium text-sidebar-muted-foreground">
            <UserPlus className="h-3.5 w-3.5" />
            {t("invitations.title")}
          </div>
          {invitations.map((invitation) => (
            <div key={invitation.conversationId} className="flex items-center gap-2 rounded-md bg-sidebar-hover px-2 py-1.5">
              <div className="min-w-0 flex-1">
                <div className="truncate text-xs font-medium">{invitation.name}</div>
                <div className="truncate text-[10px] text-sidebar-muted-foreground">
                  {t("invitations.invited_by", { name: invitation.invitedByName || invitation.invitedById })}
                </div>
              </div>
              <Button variant="ghost" size="icon" className="h-6 w-6" disabled={invitationAction === invitation.conversationId} onClick={() => void handleInvitation(invitation.conversationId, true)} title={t("invitations.accept")}>
                <Check className="h-3.5 w-3.5" />
              </Button>
              <Button variant="ghost" size="icon" className="h-6 w-6" disabled={invitationAction === invitation.conversationId} onClick={() => void handleInvitation(invitation.conversationId, false)} title={t("invitations.decline")}>
                <X className="h-3.5 w-3.5" />
              </Button>
            </div>
          ))}
        </div>
      )}
      <div className={cn(
        "contact-list__scroll flex-1 min-h-0 scroll-area",
        // Contact tabs use Virtuoso's own scroller; the watchlist needs a native one.
        sortBy === "highlighted" ? "overflow-y-auto" : "overflow-hidden"
      )}>
        {sortBy === "highlighted" ? (
          <HighlightedMessagesInbox />
        ) : (
        <div className="h-full">
          {sortBy === "unread" && filteredContacts.length === 0 && (
            <div className="flex flex-col items-center justify-center h-full py-12 px-4 text-center">
              <Inbox className="h-12 w-12 text-sidebar-muted-foreground/30 mb-4" />
              <p className="text-sm text-sidebar-muted-foreground mb-4">
                {t("no_unread_messages") || "Pas de messages non lus"}
              </p>
              <Button
                variant="outline"
                size="sm"
                onClick={() => setSortBy("last_message")}
              >
                {t("view_recent") || "Voir les messages récents"}
              </Button>
            </div>
          )}
          {filteredContacts.length > 0 && <Virtuoso
            className="h-full"
            data={filteredContacts}
            overscan={240}
            computeItemKey={(_index, contact) => contact.id}
            itemContent={(_index, contact) => {
            const providerAccount = selectedProviderFilter
              ? contact.linkedAccounts.find(
                  (account) => account.providerInstanceId === selectedProviderFilter
                )
              : undefined;
            const unreadAccount = contact.linkedAccounts.find(
              (account) =>
                (unreadCountsByConversation[accountUnreadConversationId(account)] ?? 0) > 0
            );
            const activeAccount =
              providerAccount ??
              // A meta-contact can group several providers. Prefer the account
              // that owns an unread message so its badge is calculated against
              // the right conversation even outside the "Unread" view.
              unreadAccount ??
              contact.linkedAccounts[0];
            const typingAccount = contact.linkedAccounts.find(
              (account) => (typingByConversation[accountConversationId(account)]?.length ?? 0) > 0
            );
            const conversationId = activeAccount ? accountConversationId(activeAccount) : "";
            const typingConversationId = typingAccount ? accountConversationId(typingAccount) : "";
            const unreadCount = unreadCountsByConversation[conversationId] ?? 0;
            const displayUnreadCount = formatUnreadCount(unreadCount);
            const isBadgeTracked = !badgeUntrackedConversationIds[conversationId];
            const isSelected = selectedContact?.id === contact.id;
            const isTyping = typingConversationId !== "";
            const messageCount = messageCountByConversation[conversationId] ?? 0;
            // A real-time unread message can reach the read store before the
            // debounced database count refresh. Do not present that active
            // conversation as an empty, disabled-looking sync placeholder.
            const isEmptyDuringSync =
              syncStatus === "syncing" && messageCount === 0 && unreadCount === 0;

            const isGroup = activeAccount?.isGroup;
            const lastMessage = lastMessages[conversationId];
            const latestReaction = reactionActivities[conversationId]?.latest;
            const isReactionLatest = Boolean(latestReaction && (
              !lastMessage || timeToDate(latestReaction.timestamp) >= timeToDate(lastMessage.timestamp)
            ));
            const lastActivity = isReactionLatest ? latestReaction?.timestamp : lastMessage?.timestamp;
            const lastActivityLabel = lastActivity
              ? formatConversationTimestamp(timeToDate(lastActivity), i18n.language, t)
              : "";
            const activeProvider = configuredProviders.find(
              (provider) => (provider.instanceId || provider.id) === activeAccount?.providerInstanceId
            );
            const protocolId = activeProvider?.id ?? activeAccount?.protocol;
            const selectedContactForAccount =
              activeAccount && contact.linkedAccounts[0] !== activeAccount
                ? {
                    ...contact,
                    linkedAccounts: [
                      activeAccount,
                      ...contact.linkedAccounts.filter((account) => account !== activeAccount),
                    ],
                  } as models.MetaContact
                : contact;

            const checkPresenceMatch = () => {
              if (isGroup) return false;
              const statusMatch = contact.linkedAccounts.some(
                (account) => account.status === "online"
              );
              if (statusMatch) return true;
              return contact.linkedAccounts.some(
                (account) => presenceMap[account.userId] === true
              );
            };

            const isOnline = checkPresenceMatch();
            const isCurrentUser = false;

            return (
              <div
                style={{ containIntrinsicSize: "0 56px" }}
                className={cn(
                  "contact-list__item mx-1.5 flex items-center space-x-3 px-2 py-2 rounded-lg cursor-pointer transition-colors",
                  isSelected
                    ? "bg-sidebar-active text-sidebar-active-foreground"
                    : "text-sidebar-foreground hover:bg-sidebar-hover",
                  isEmptyDuringSync && "opacity-50",
                  !isSelected && unreadCount > 0 && "bg-sidebar-hover/60"
                )}
                onClick={async () => {
                  const request = ++conversationOpenRequestRef.current;
                  // Open the oldest unread message across the main timeline and threads,
                  // regardless of the conversation list sort order.
                  setUnreadNavigationTarget(null);
                  setMessageSearchTargetId(null);
                  setSelectedThreadId(null);
                  setShowThreads(false);
                  // Select first. Resolving unread locations must never publish a
                  // search target into the conversation that was open before it.
                  setSelectedContact(selectedContactForAccount);
                  if (unreadCount > 0 && conversationId) {
                    const unreadIds = Object.entries(readStateByConversation[conversationId] ?? {})
                      .filter(([key, isRead]) => !key.startsWith("_") && !isRead)
                      .map(([messageId]) => messageId);
                    try {
                      const locations = (await GetUnreadMessageLocations(conversationId, unreadIds)) ?? [];
                      if (request !== conversationOpenRequestRef.current ||
                          useAppStore.getState().selectedContact?.id !== selectedContactForAccount.id) return;
                      locations.forEach((location) => {
                        if (location.isFromMe) markAsReadSilently(conversationId, location.messageId);
                      });
                      const oldest = locations.find((location) => !location.isFromMe);
                      if (oldest) {
                        setUnreadNavigationTarget({
                          conversationId,
                          messageId: oldest.messageId,
                          threadId: oldest.threadId || undefined,
                        });
                        if (oldest.threadId) {
                          setSelectedThreadParentMessage(null);
                          setSelectedThreadId(oldest.threadId);
                        }
                      } else {
                        const reaction = reactionActivities[conversationId]?.latest;
                        if (reaction) {
                          if (reaction.threadId) {
                            setSelectedThreadParentMessage(null);
                            setSelectedThreadId(reaction.threadId);
                          }
                        }
                      }
                    } catch (error) {
                      console.error("Failed to locate oldest unread message:", error);
                    }
                  }
                }}
              >
                <div className="contact-list__item-avatar relative">
                  <Avatar>
                    <AvatarImage src={contact.avatarUrl} alt={contact.displayName} />
                    <AvatarFallback>
                      {contact.displayName.substring(0, 2).toUpperCase()}
                    </AvatarFallback>
                  </Avatar>
                  {/* Status emoji overlay */}
                  {!isCurrentUser && (() => {
                    const statusEmojiData = getContactStatusEmoji(contact);
                    if (statusEmojiData) {
                      return (
                        <div
                          className="absolute -top-1 -left-1 bg-background rounded-full p-0.5 border border-border shadow-sm flex items-center justify-center "
                          title={statusEmojiData.statusText}
                        >
                          <Emoji
                            emoji={statusEmojiData.emoji}
                            providerInstanceId={statusEmojiData.providerInstanceId}
                            size={12}
                          />
                        </div>
                      );
                    }
                    return null;
                  })()}
                  {!isCurrentUser && !isTyping && !isGroup && (() => {
                    // Get status from linked accounts (prefer first account with a status)
                    const accountStatus = contact.linkedAccounts.find(acc => acc.status && acc.status !== "offline")?.status || null;
                    const status = accountStatus || (isOnline ? "online" : null);

                    if (!status) return null;

                    // Special handling for meeting status - show calendar icon
                    if (status === "meeting") {
                      return (
                    <div
                          className="absolute -bottom-0.5 -right-0.5 h-3.5 w-3.5 rounded bg-blue-500 border-2 border-sidebar flex items-center justify-center"
                          title={t("meeting") || "En réunion"}
                        >
                          <Calendar className="h-2 w-2 text-white" />
                        </div>
                      );
                    }

                    // Determine status badge color and title for other statuses
                    let bgColor = "";
                    let titleText = "";

                    switch (status) {
                      case "online":
                        bgColor = "bg-green-500";
                        titleText = t("online");
                        break;
                      case "away":
                        bgColor = "bg-yellow-500";
                        titleText = t("away") || "Away";
                        break;
                      case "busy":
                        bgColor = "bg-red-500";
                        titleText = t("busy") || "Busy";
                        break;
                      case "holiday":
                        bgColor = "bg-purple-500";
                        titleText = t("holiday") || "Holiday";
                        break;
                      default:
                        bgColor = "bg-gray-500";
                        titleText = status;
                    }

                    return (
                      <div
                        className={`absolute -bottom-0.5 -right-0.5 h-3 w-3 rounded-full ${bgColor} border-2 border-sidebar`}
                        title={titleText}
                    />
                    );
                  })()}
                </div>
                <div className="contact-list__item-content flex flex-col flex-1 min-w-0">
                  <div className="flex items-center gap-2">
                    <span className={cn(
                      "contact-list__item-name text-sm truncate",
                      unreadCount > 0 ? "font-semibold" : "font-medium"
                    )}>
                      {contact.displayName}
                    </span>
                    {!isBadgeTracked && (
                      <BellOff
                        className="contact-list__muted-icon h-3.5 w-3.5 shrink-0 text-sidebar-muted-foreground"
                        aria-label={t("conversation_muted")}
                      >
                        <title>{t("conversation_muted")}</title>
                      </BellOff>
                    )}
                    <div className="ml-auto flex items-center gap-1.5 shrink-0">
                      {hasActiveCallByConversation[conversationId] && (
                        <div
                          className="inline-flex items-center justify-center rounded-full bg-orange-600 dark:bg-orange-500 p-1.5"
                          title={t("call.activeCall")}
                          aria-label={t("call.activeCall")}
                        >
                          <Phone className="h-3 w-3 text-white" />
                        </div>
                      )}
                      {lastActivityLabel && (
                        <span className="contact-list__item-time text-[11px] text-sidebar-muted-foreground">
                          {lastActivityLabel}
                        </span>
                      )}
                    </div>
                  </div>
                  <div className="contact-list__item-summary flex min-h-5 items-center gap-2">
                  <div className="contact-list__item-preview-wrap min-w-0 flex-1">
                  {/* Last message preview */}
                  {(() => {
                    if (isTyping) {
                      return <TypingIndicator conversationId={typingConversationId} variant="list" />;
                    }
                    const reaction = latestReaction;
                    if (reaction && isReactionLatest) {
                      const actor = reaction.userName?.trim() || (!isGroup ? contact.displayName : reaction.userId || t("contact"));
                      return (
                        <div className={cn(
                          "contact-list__item-preview mt-0.5 flex h-4 max-h-4 min-w-0 items-baseline gap-1 overflow-hidden whitespace-nowrap text-left text-xs leading-4",
                          isSelected ? "opacity-75" : "text-sidebar-muted-foreground"
                        )}>
                          <span className="max-w-[35%] shrink-0 truncate text-[11px] font-medium" title={actor}>{actor}</span>
                          <span className="shrink-0">{t("reaction_preview_action")}</span>
                          <Emoji emoji={reaction.emoji} providerInstanceId={reaction.providerInstanceId} size={12} />
                          <span className="min-w-0 truncate">{t("reaction_preview_target")}</span>
                        </div>
                      );
                    }
                    const previewText = lastMessage?.body?.trim() ||
                      getFirstAttachmentFileName(lastMessage?.attachments);
                    if (previewText) {
                      const senderName = lastMessage?.isFromMe
                        ? t("you")
                        : lastMessage?.senderName?.trim() || (!isGroup ? contact.displayName : t("contact"));
                      return (
                        <div className={cn(
                          "contact-list__item-preview mt-0.5 flex h-4 max-h-4 min-w-0 items-baseline overflow-hidden whitespace-nowrap text-left text-xs leading-4",
                          isSelected ? "opacity-75" : "text-sidebar-muted-foreground"
                        )}>
                          <span className="max-w-[35%] shrink-0 truncate text-[11px] font-medium" title={senderName}>
                            {senderName}
                          </span>
                          <span className="mr-1 shrink-0" aria-hidden="true">:</span>
                          <span className="min-w-0 flex-1 truncate [&_*]:inline [&_br]:hidden [&_li]:list-none [&_ol]:m-0 [&_ol]:p-0 [&_ul]:m-0 [&_ul]:p-0">
                            <MessageText
                              text={previewText}
                              providerInstanceId={contact.linkedAccounts[0]?.providerInstanceId}
                              emojiSize={12}
                              className="inline"
                              preview={true}
                            />
                          </span>
                        </div>
                      );
                    }
                    return null;
                  })()}
                  </div>
                  {unreadCount > 0 && (
                    <span
                      className={cn(
                        "contact-list__unread-badge inline-flex shrink-0 min-w-[1.5rem] justify-center rounded-full px-1.5 py-0.5 text-[10px] font-semibold",
                        isBadgeTracked
                          ? "bg-primary text-primary-foreground"
                          : "bg-muted-foreground/35 text-foreground"
                      )}
                      aria-label={t(
                        isBadgeTracked ? "tracked_unread_badge_aria" : "untracked_unread_badge_aria",
                        { count: unreadCount }
                      )}
                    >
                      {displayUnreadCount}
                    </span>
                  )}
                  {/* Last on the row so it stays aligned under the time, with or without a badge. */}
                  {protocolId && (
                    <span
                      className="contact-list__item-provider shrink-0 opacity-50 transition-opacity [.contact-list__item:hover_&]:opacity-100"
                      title={activeProvider?.instanceName || activeProvider?.name}
                    >
                      <ProtocolIcon protocol={protocolId} size={13} />
                    </span>
                  )}
                  </div>
                </div>
              </div>
            );
            }}
          />}
        </div>
        )}
      </div>


      <CommunicationStatsDialog open={isStatsOpen} onOpenChange={setIsStatsOpen} />
      <NewConversationModal
        open={isNewConversationModalOpen}
        onOpenChange={setIsNewConversationModalOpen}
      />
    </div>
  );
}
