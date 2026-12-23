import { Avatar, AvatarFallback, AvatarImage } from "@/components/ui/avatar";
import type { KeyboardEvent, RefObject } from "react";
import { cn, extractFirstUrl, timeToDate } from "@/lib/utils";
import { getColorFromString, getMessageDomId, startsMessageGroup, getQuotedSenderDisplayName, getSenderDisplayName, isDifferentDay, normalizeSerializedQuotedReply } from "@/lib/messageUtils";
import { mergePhotoGroupAttachments, mergePhotoGroupBody } from "@/lib/photoMessageGroups";

import { CallMessage } from "./CallMessage";
import { LinkPreviewCard } from "./LinkPreviewCard";
import { MessageActions } from "./MessageActions";
import { MessageEditComposer } from "./MessageEditComposer";
import { MessageAttachments } from "./MessageAttachments";
import { MessageDateSeparator } from "./MessageDateSeparator";
import { MessageReactions } from "./MessageReactions";
import { MessageStatus } from "./MessageStatus";
import { MessageText } from "./MessageText";
import { MessageThreadPreview } from "./MessageThreadPreview";
import { MessageUnreadDivider } from "./MessageUnreadDivider";
import { PollMessage } from "./PollMessage";
import type { VirtuosoHandle } from "react-virtuoso";
import { hasStructuredAdaptiveCard, shouldHideAdaptiveCardBody } from "./StructuredAdaptiveCard";
import { models } from "../../wailsjs/go/models";
import { sameUserId } from "@/lib/userIdentity";
import { useAppStore } from "@/lib/store";
import { useTranslation } from "react-i18next";

export interface MessageHandlers {
  onToggleDeletedMessage: (id: string) => void;
  onEditMessage: (message: models.Message) => void;
  onDeleteClick: (message: models.Message) => void;
  onReplyClick: (message: models.Message) => void;
  onForwardClick: (message: models.Message, groupedMessages?: models.Message[]) => void;
  onPinClick: (message: models.Message) => void;
  isMessagePinned: (message: models.Message) => boolean;
  onReaction: (message: models.Message, emoji: string) => void;
  onRetrySend: (message: models.Message) => void;
  onDeleteLocalMessage: (message: models.Message) => void;
  onSaveEdit: (skipValidation?: boolean) => void;
  onCancelEdit: () => void;
  onThreadClick: (parentMsgId: string, message: models.Message) => void;
  onAvatarClick: (url: string | undefined, name?: string) => void;
  onContactAvatarClick: (message: models.Message, name: string) => void;
  onNavigateToEdit: (direction: "up" | "down", returnFocusToInput?: () => void) => void;
  onEditKeyDown: (event: KeyboardEvent<HTMLTextAreaElement>) => void;
  onEditBlur: (relatedTarget: EventTarget | null) => void;
  editingInputRef: RefObject<HTMLTextAreaElement | null>;
  setOpenActionsMessageId: (id: string | null) => void;
  showToast: (message: string, type?: "error" | "success" | "info", action?: { label: string; onClick: () => void }) => void;
}

interface MessageBubbleItemProps {
  message: models.Message;
  index: number;
  mainMessages: models.Message[];
  conversationId: string;
  providerInstanceId: string | undefined;
  protocol: string | undefined;
  isGroupConversation: boolean;
  conversationReadState: Record<string, boolean>;
  firstUnreadMessageId: string | null;
  unreadMessageCount: number;
  isTypingInInput: boolean;
  separatorDismissed: boolean;
  revealedDeletedMessages: Set<string>;
  editingMessageId: string | null;
  editingText: string;
  setEditingText: (text: string) => void;
  editingInputRef: RefObject<HTMLTextAreaElement | null>;
  openActionsMessageId: string | null;
  currentUserId: string | undefined;
  groupParticipants?: models.GroupParticipant[];
  participantNames: Map<string, string>;
  threadsByParent: Record<string, models.Message[]>;
  threadReplyCounts: Record<string, number>;
  threadParticipantsByParent: Record<string, models.ThreadParticipant[]>;
  unreadThreadIds: ReadonlySet<string>;
  highlightedMessageIds: ReadonlySet<string>;
  virtuosoRef: RefObject<VirtuosoHandle | null>;
  handlers: MessageHandlers;
  photoGroupMessages?: models.Message[];
  displayIndexByMessageId?: Map<string, number>;
}

export function MessageBubbleItem({
  message,
  index,
  mainMessages,
  conversationId,
  providerInstanceId,
  protocol,
  isGroupConversation,
  conversationReadState,
  firstUnreadMessageId,
  unreadMessageCount,
  isTypingInInput,
  separatorDismissed,
  revealedDeletedMessages,
  editingMessageId,
  editingText,
  setEditingText,
  editingInputRef,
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
  photoGroupMessages,
  displayIndexByMessageId,
}: MessageBubbleItemProps) {
  const senderAvatarUrl = message.senderAvatarUrl || groupParticipants?.find(
    (participant) => participant.userId === message.senderId
  )?.avatarUrl;
  const { t } = useTranslation();
  const capabilities = useAppStore((state) => state.capabilities);
  // Older cache rows can contain Loom's serialized quote representation instead
  // of canonical reply fields. Normalize at the final render boundary.
  message = normalizeSerializedQuotedReply(message);
  const messageId = getMessageDomId(message);
  const prevMessage = index > 0 ? mainMessages[index - 1] : null;
  const prevMessageDate = prevMessage ? timeToDate(prevMessage.timestamp) : null;
  const messageDate = timeToDate(message.timestamp);
  const showDateSeparator = isDifferentDay(messageDate, prevMessageDate);

  const timestamp = timeToDate(message.timestamp);
  const timeString = `${timestamp.getHours().toString().padStart(2, "0")}:${timestamp.getMinutes().toString().padStart(2, "0")}`;

  const isUnread = conversationReadState[messageId] === false;
  const showUnreadDivider = messageId === firstUnreadMessageId && !isTypingInInput && !separatorDismissed;

  const startsGroup = showUnreadDivider || startsMessageGroup(message, prevMessage);

  const isDeleted = Boolean(message.isDeleted);
  const isDeletedRevealed = isDeleted && revealedDeletedMessages.has(messageId);
  const showDeletedPlaceholder = isDeleted && !isDeletedRevealed;
  const isPending = Boolean((message as unknown as Record<string, unknown>).isPending);
  const sendFailed = Boolean((message as unknown as Record<string, unknown>).sendFailed);
  const isHighlighted = (
    highlightedMessageIds.has(message.protocolMsgId) ||
    (message.highlightReasons?.length ?? 0) > 0 ||
    (photoGroupMessages?.some((item) =>
      highlightedMessageIds.has(item.protocolMsgId) || (item.highlightReasons?.length ?? 0) > 0
    ) ?? false)
  );
  const displayedBody = photoGroupMessages && photoGroupMessages.length > 1
    ? mergePhotoGroupBody(photoGroupMessages)
    : message.body;
	const hasStructuredCard = hasStructuredAdaptiveCard(message.attachments);

  const resolvedSenderName = (!message.isFromMe && message.senderId)
    ? (participantNames.get(message.senderId) || message.senderName)
    : message.senderName;
  const displayName = getSenderDisplayName(resolvedSenderName, message.senderId, message.isFromMe, t);

  const threadMessages = threadsByParent[message.protocolMsgId] ?? [];
  const threadReplyCount = threadReplyCounts[message.protocolMsgId] ?? threadMessages.length;
  const hasThread = threadReplyCount > 0;
  const hasUnreadInThread = hasThread && (
    unreadThreadIds.has(message.protocolMsgId) ||
    threadMessages.some((msg) => !msg.isFromMe && conversationReadState[getMessageDomId(msg)] === false)
  );
  const previewUrl = (!isDeleted && displayedBody && !message.poll) ? extractFirstUrl(displayedBody) : null;

  const baseBubbleColorClass = message.isFromMe ? "bg-own-message text-own-message-foreground" : "bg-muted text-foreground";
  const deletedPlaceholderClass = message.isFromMe ? "bg-own-message/60 text-own-message-foreground/80" : "bg-muted/70 text-muted-foreground";
  const deletedRevealedClass = message.isFromMe ? "bg-own-message text-own-message-foreground" : "bg-muted text-foreground";
  const bubbleClass = cn(
    "message-bubble__body rounded-2xl px-3 py-2 transition-colors border border-transparent text-left",
    isDeleted ? (isDeletedRevealed ? deletedRevealedClass : deletedPlaceholderClass) : baseBubbleColorClass,
    isPending && "opacity-70",
    sendFailed && "border border-destructive bg-destructive/10 opacity-80",
    isDeleted && "border-dashed border-destructive/60 cursor-pointer group",
    isHighlighted && "border-amber-400"
  );

  const deletedInteractionHandlers = isDeleted
    ? {
        role: "button" as const,
        tabIndex: 0,
        onClick: () => handlers.onToggleDeletedMessage(messageId),
        onKeyDown: (event: KeyboardEvent<HTMLDivElement>) => {
          if (event.key === "Enter" || event.key === " ") {
            event.preventDefault();
            handlers.onToggleDeletedMessage(messageId);
          }
        },
      }
    : {};

  if (message.callType) {
    return (
      <div className="flow-root space-y-2">
        {showDateSeparator && <MessageDateSeparator date={messageDate} />}
        {showUnreadDivider && <MessageUnreadDivider count={unreadMessageCount} />}
        <div data-message-id={messageId} className={cn("scroll-mt-28 rounded-xl", isHighlighted && "mt-2 bg-amber-400/10 ring-2 ring-amber-400/70")}>
          <CallMessage message={message} layout="bubble" isGroup={isGroupConversation} />
        </div>
      </div>
    );
  }

  return (
    <div className={cn("message-bubble flow-root", startsGroup ? "pt-3" : "pt-0.5")}>
      {showDateSeparator && <MessageDateSeparator date={messageDate} />}
      {showUnreadDivider && <MessageUnreadDivider count={unreadMessageCount} />}
      <div
        data-message-id={messageId}
        className={cn(
          "message-bubble__row scroll-mt-28 group rounded-xl transition-colors",
          isHighlighted && "mt-2 bg-amber-400/10 ring-2 ring-amber-400/70 p-2"
        )}
        onMouseEnter={() => handlers.setOpenActionsMessageId(messageId)}
        onMouseLeave={() => handlers.setOpenActionsMessageId(null)}
      >
        <div className={cn("flex items-start gap-3", message.isFromMe && "justify-end")}>
          {!message.isFromMe && (
            <div className="message-bubble__avatar w-8 shrink-0">
              {startsGroup && (
                <button onClick={() => handlers.onContactAvatarClick(message, displayName)} className="block">
                  <Avatar className="h-8 w-8 cursor-pointer hover:opacity-80 transition-opacity">
                    <AvatarImage src={senderAvatarUrl} />
                    <AvatarFallback className="text-xs">{displayName.substring(0, 2).toUpperCase()}</AvatarFallback>
                  </Avatar>
                </button>
              )}
            </div>
          )}
          <div className={cn("message-bubble__column relative flex min-w-0 max-w-[80%] flex-col gap-1 group/bubble", message.isFromMe ? "items-end" : "items-start")}>
            {!isDeleted && editingMessageId !== messageId && (!photoGroupMessages || photoGroupMessages.length === 1) && (
              <div className={cn("message-bubble__actions absolute bottom-full z-20 -mb-1.5 opacity-0 pointer-events-none transition-opacity group-hover/bubble:opacity-100 group-hover/bubble:pointer-events-auto has-[:focus-visible]:opacity-100 has-[:focus-visible]:pointer-events-auto has-[[data-state=open]]:opacity-100 has-[[data-state=open]]:pointer-events-auto", message.isFromMe ? "right-0" : "left-0")}>
                <MessageActions
                  aiMessage={message}
                  isFromMe={message.isFromMe}
                  hasAttachments={Boolean(message.attachments?.trim())}
                  onEdit={() => handlers.onEditMessage(message)}
                  onDelete={() => handlers.onDeleteClick(message)}
                  onReply={() => handlers.onReplyClick(message)}
                  onForward={() => handlers.onForwardClick(message, photoGroupMessages)}
                  onPin={() => handlers.onPinClick(message)}
                  isPinned={handlers.isMessagePinned(message)}
                  onReact={(emoji) => handlers.onReaction(message, emoji)}
                  onStartThread={() => handlers.onThreadClick(message.protocolMsgId, message)}
                  currentReactions={(message.reactions || []).filter((r) => sameUserId(r.userId, currentUserId)).map((r) => r.emoji)}
                  messageId={messageId}
                  openActionsMessageId={openActionsMessageId}
                  provider={protocol}
                  instanceId={providerInstanceId}
                />
              </div>
            )}
            <div className="relative max-w-full">
              <div className={bubbleClass} aria-live="polite" aria-label={isUnread ? t("unread_message_label") : undefined} {...deletedInteractionHandlers}>
                {startsGroup && isGroupConversation && !message.isFromMe && (
                  <div className="message-bubble__sender mb-0.5 text-xs font-semibold" style={{ color: getColorFromString(displayName) }}>
                    {displayName}
                  </div>
                )}
                {/* Short messages keep their time on the same line; longer ones wrap it below. */}
                <div className="message-bubble__layout flex flex-wrap items-end justify-end gap-x-3">
                <div className={cn("message-bubble__content mr-auto min-w-0 max-w-full", editingMessageId === messageId && "basis-full")}>
                {sendFailed && (
                  <div className="text-xs text-destructive mb-1 flex items-center gap-2">
                    <span>{t("send_failed") || "Envoi échoué"}</span>
                    <button className="px-2 py-1 text-xs rounded bg-primary text-primary-foreground hover:bg-primary/90" onClick={() => handlers.onRetrySend(message)}>
                      {t("resend") || "Renvoyer"}
                    </button>
                    <button className="px-2 py-1 text-xs rounded border border-destructive text-destructive hover:bg-destructive/10" onClick={() => handlers.onDeleteLocalMessage(message)}>
                      {t("delete") || "Supprimer"}
                    </button>
                  </div>
                )}
                {editingMessageId === messageId ? (
                  <div className="flex flex-col gap-2">
                    <MessageEditComposer
                      providerInstanceId={providerInstanceId}
                      value={editingText}
                      onChange={setEditingText}
                      onSave={() => handlers.onSaveEdit()}
                      onCancel={handlers.onCancelEdit}
                      onBlur={handlers.onEditBlur}
                      onNavigateToEdit={handlers.onNavigateToEdit}
                      onMarkdownKeyDown={handlers.onEditKeyDown}
                      textareaRef={editingInputRef}
                    />
                    <div className="flex gap-2 justify-end">
                      <button onClick={handlers.onCancelEdit} className="text-xs px-2 py-1 rounded hover:bg-muted">{t("cancel")}</button>
                      <button onClick={() => handlers.onSaveEdit(false)} className="text-xs px-2 py-1 rounded bg-primary text-primary-foreground hover:bg-primary/90">{t("save")}</button>
                    </div>
                  </div>
                ) : (
                  <>
                    {message.isForwarded && (
                      <div className="mb-1 text-xs italic opacity-60">{t("forwarded")}</div>
                    )}
                    {message.quotedMessageId && message.quotedBody && (
                      <div
                        className={cn(
                          "mb-2 pl-3 pr-2 py-1.5 border-l-[3px] cursor-pointer rounded-r transition-colors text-left",
                          message.isFromMe
                            ? "border-primary bg-own-message-foreground/5 hover:bg-own-message-foreground/10"
                            : "border-primary bg-background/60 hover:bg-background"
                        )}
                        onClick={() => {
                          const quotedId = message.quotedMessageId || "";
                          const quotedMessage = mainMessages.find((m) => m.protocolMsgId === quotedId || getMessageDomId(m) === quotedId);
                          const quotedIdx = quotedMessage
                            ? (displayIndexByMessageId?.get(getMessageDomId(quotedMessage)) ?? mainMessages.indexOf(quotedMessage))
                            : -1;
                          if (quotedIdx >= 0) virtuosoRef.current?.scrollToIndex({ index: quotedIdx, behavior: "smooth", align: "center" });
                        }}
                      >
                        <div className={cn(
                          "text-xs font-semibold mb-0.5 text-left flex items-center gap-1.5",
                          "text-primary"
                        )}>
                          {getQuotedSenderDisplayName(message, mainMessages, participantNames, currentUserId, t("you"), t("contact"))}
                        </div>
                        <div className={cn("text-xs md:text-sm line-clamp-2 text-left", message.isFromMe ? "text-own-message-foreground/80" : "text-foreground/80")}>
                          <MessageText text={message.quotedBody} providerInstanceId={providerInstanceId} emojiSize={14} isFromMe={message.isFromMe} />
                        </div>
                      </div>
                    )}
					{displayedBody?.trim() && !shouldHideAdaptiveCardBody(message.attachments) && !message.poll && (
                      <>
                        <MessageText text={displayedBody} mentions={displayedBody === message.body ? message.mentions : undefined} providerInstanceId={providerInstanceId} className="whitespace-pre-wrap" isFromMe={message.isFromMe} />
						{previewUrl && !hasStructuredCard && <LinkPreviewCard url={previewUrl} isFromMe={message.isFromMe} />}
                      </>
                    )}
					{message.poll && (
					  <PollMessage
					    poll={message.poll}
					    conversationId={conversationId}
					    messageId={message.protocolMsgId}
					    canVote={Boolean(providerInstanceId && capabilities[providerInstanceId]?.supportsPollVoting)}
					    isFromMe={message.isFromMe}
					    showToast={handlers.showToast}
					  />
					)}
                  </>
                )}
                {message.attachments?.trim() && (
                  <MessageAttachments attachments={photoGroupMessages && photoGroupMessages.length > 1 ? mergePhotoGroupAttachments(photoGroupMessages) : message.attachments} isFromMe={message.isFromMe} layout="bubble" conversationID={conversationId} messageID={String(message.id)} showToast={handlers.showToast} galleryMessages={photoGroupMessages} messageHandlers={handlers} providerInstanceId={providerInstanceId} protocol={protocol} currentUserId={currentUserId} participantNames={participantNames} allMessages={mainMessages} isGroupConversation={isGroupConversation} />
                )}
                {!displayedBody?.trim() && !message.attachments?.trim() && !message.poll && (
                  <p className="text-sm opacity-70 italic">{t("empty_message")}</p>
                )}
                {isDeleted && <div className="flex flex-col mt-1">
                  {showDeletedPlaceholder && (
                    <div className="text-xs italic text-muted-foreground/80 flex items-center gap-2 leading-none">
                      <span>{t("message_deleted")}</span>
                      <span className="text-[10px] uppercase tracking-wide hidden group-hover:inline">{t("click_to_view_deleted")}</span>
                    </div>
                  )}
                  {isDeleted && isDeletedRevealed && (
                    <span className="text-[11px] font-semibold uppercase tracking-wide text-destructive/80">{t("deleted_message_badge")}</span>
                  )}
                </div>}
                </div>
                {editingMessageId !== messageId && (
                  <div className="message-bubble__meta flex shrink-0 items-center gap-1 text-[11px] leading-4">
                    {message.isEdited && <span className="italic opacity-70">{t("edited")}</span>}
                    <time className="opacity-70" dateTime={timestamp.toISOString()}>{timeString}</time>
                    <span className="message-bubble__status contents" onClick={(event) => event.stopPropagation()}>
                      <MessageStatus message={message} isGroup={isGroupConversation} groupParticipants={groupParticipants} allMessages={mainMessages} participantNames={participantNames} layout="bubble" />
                    </span>
                  </div>
                )}
                </div>
              </div>
            </div>
          </div>
          {message.isFromMe && (
            <div className="message-bubble__avatar w-8 shrink-0">
              {startsGroup && (
                <button onClick={() => handlers.onContactAvatarClick(message, t("you"))} className="block">
                  <Avatar className="h-8 w-8 cursor-pointer hover:opacity-80 transition-opacity">
                    <AvatarImage src={message.senderAvatarUrl || ""} />
                    <AvatarFallback className="text-xs">{t("me")}</AvatarFallback>
                  </Avatar>
                </button>
              )}
            </div>
          )}
        </div>
        {(hasThread || (message.reactions && message.reactions.length > 0)) && (
          <div className={cn("flex items-stretch flex-wrap gap-1 mt-1", message.isFromMe ? "mr-11 justify-end" : "ml-11")}>
            {hasThread && (
              <MessageThreadPreview
                threadMessages={threadMessages}
                summaryParticipants={threadParticipantsByParent[message.protocolMsgId] ?? []}
                replyCount={threadReplyCount}
                hasUnread={hasUnreadInThread}
                onThreadClick={() => handlers.onThreadClick(message.protocolMsgId, message)}
              />
            )}
            {message.reactions && message.reactions.length > 0 && (
              <MessageReactions
                message={message}
                reactions={message.reactions}
                isGroup={isGroupConversation}
                participantNames={participantNames}
                currentUserId={currentUserId}
                providerInstanceId={providerInstanceId}
                allMessages={mainMessages}
                onReactionClick={(emoji) => handlers.onReaction(message, emoji)}
                className="mt-0"
              />
            )}
          </div>
        )}
      </div>
    </div>
  );
}
