import { Copy, Download, Edit, Forward, MessageSquare, MoreVertical, Pin, Reply, Sparkles, Trash2 } from "lucide-react";
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "@/components/ui/popover";
import { useEffect, useRef, useState } from "react";

import { Button } from "@/components/ui/button";
import { ReactionPicker } from "./ReactionPicker";
import { cn } from "@/lib/utils";
import { useAppStore } from "@/lib/store";
import { useTranslation } from "react-i18next";
import { useAIStore } from "@/lib/aiStore";
import type { AIMessageText } from "@/lib/aiPrompt";
import { messageMutationActions } from "@/lib/messageActionPolicy";

interface MessageActionsProps {
  aiMessage?: AIMessageText;
  isFromMe: boolean;
  hasAttachments: boolean;
  onEdit: () => void;
  onDelete: () => void;
  onDownload?: () => void;
  onCopy?: () => void;
  onReply?: () => void;
  onReact?: (emoji: string) => void;
  onStartThread?: () => void;
  onForward?: () => void;
  onPin?: () => void;
  isPinned?: boolean;
  currentReactions?: string[];
  className?: string;
  messageId?: string;
  openActionsMessageId?: string | null;
  provider?: string;
  instanceId?: string;
  showEdit?: boolean;
  showDeleteForAll?: boolean;
}

export function MessageActions({
  aiMessage,
  isFromMe,
  onEdit,
  onDelete,
  onDownload,
  onCopy,
  onReply,
  onReact,
  onStartThread,
  onForward,
  onPin,
  isPinned = false,
  currentReactions = [],
  className,
  messageId,
  openActionsMessageId,
  provider,
  instanceId,
  showEdit = true,
  showDeleteForAll = false,
}: MessageActionsProps) {
  const { t } = useTranslation();
  const capabilities = useAppStore((state) => state.capabilities);
  const setAIMessage = useAIStore((state) => state.setMessage);
  const [internalOpen, setInternalOpen] = useState(false);
  const [reactionPickerOpen, setReactionPickerOpen] = useState(false);

  const supportsReactions = instanceId ? capabilities[instanceId]?.supportsReactions ?? true : true;
  const supportsThreads = instanceId ? capabilities[instanceId]?.supportsThreads ?? false : false;
  const supportsPinMessage = instanceId ? capabilities[instanceId]?.supportsPinMessage ?? false : false;
  const { canEdit, canDelete } = messageMutationActions(
    instanceId ? capabilities[instanceId] : undefined, isFromMe, showEdit, showDeleteForAll,
  );
  const usesNamedReactions = instanceId
    ? !(capabilities[instanceId]?.nativeEmojiReactions ?? false)
    : false;

  // Only allow popover to be open if this message is being hovered
  const canBeOpen = reactionPickerOpen || !messageId || openActionsMessageId === messageId;
  // Close popover automatically when message loses focus
  const open = internalOpen && canBeOpen;

  // Close popover when message loses focus
  // Use a ref to track if we should close to avoid setState in effect warning
  const shouldCloseRef = useRef(false);
  useEffect(() => {
    if (!canBeOpen && internalOpen) {
      shouldCloseRef.current = true;
      // Use requestAnimationFrame to defer state update
      requestAnimationFrame(() => {
        if (shouldCloseRef.current) {
          setInternalOpen(false);
          shouldCloseRef.current = false;
        }
      });
    }
  }, [canBeOpen, internalOpen]);

  return (
    <div className={cn("flex items-center gap-1 bg-background border border-border rounded-lg shadow-sm p-1", className)}>
      {onReply && (
        <Button
          variant="ghost"
          size="icon"
          className="h-6 w-6 hover:bg-muted"
          onClick={(e) => {
            e.stopPropagation();
            onReply();
          }}
          title={t("reply_to_message")}
        >
          <Reply className="h-4 w-4" />
        </Button>
      )}
      {onStartThread && supportsThreads && (
        <Button
          variant="ghost"
          size="icon"
          className="h-6 w-6 hover:bg-muted"
          onClick={(e) => {
            e.stopPropagation();
            onStartThread();
          }}
          title={t("start_thread")}
        >
          <MessageSquare className="h-4 w-4" />
        </Button>
      )}
      {onForward && (
        <Button
          variant="ghost"
          size="icon"
          className="h-6 w-6 hover:bg-muted"
          onClick={(e) => {
            e.stopPropagation();
            onForward();
          }}
          title={t("forward_message")}
        >
          <Forward className="h-4 w-4" />
        </Button>
      )}
      {onPin && supportsPinMessage && (
        <Button
          variant="ghost"
          size="icon"
          className={cn("h-6 w-6 hover:bg-muted", isPinned && "text-primary")}
          onClick={(e) => { e.stopPropagation(); onPin(); }}
          title={t(isPinned ? "unpin_message" : "pin_message")}
        >
          <Pin className="h-4 w-4" />
        </Button>
      )}
      {onReact && supportsReactions && (
        <ReactionPicker
          onReactionSelect={onReact}
          currentReactions={currentReactions}
          provider={provider}
          instanceId={instanceId}
          usesNamedReactions={usesNamedReactions}
          onOpenChange={setReactionPickerOpen}
        />
      )}
      {aiMessage?.body.trim() && (
        <Button
          variant="ghost"
          size="icon"
          className="h-6 w-6 hover:bg-muted"
          title={t("ai_message")}
          aria-label={t("ai_message")}
          onClick={(event) => {
            event.stopPropagation();
            setInternalOpen(false);
            setAIMessage({ body: aiMessage.body, quotedBody: aiMessage.quotedBody });
          }}
        >
          <Sparkles className="h-4 w-4" />
        </Button>
      )}
      {(canEdit || canDelete || onDownload || onCopy) && (
        <Popover open={open} onOpenChange={setInternalOpen}>
          <PopoverTrigger asChild>
            <Button
              variant="ghost"
              size="icon"
              className="h-6 w-6 hover:bg-muted"
              onClick={(e) => e.stopPropagation()}
            >
              <MoreVertical className="h-4 w-4" />
              <span className="sr-only">{t("message_actions")}</span>
            </Button>
          </PopoverTrigger>
          <PopoverContent className="w-40 p-1 border" align="end">
            <div className="flex flex-col">
              {canEdit && (
                <Button
                  variant="ghost"
                  className="justify-start gap-2 h-9"
                  onClick={(e) => {
                    e.stopPropagation();
                    onEdit();
                  }}
                >
                  <Edit className="h-4 w-4" />
                  {t("edit_message")}
                </Button>
              )}
              {onDownload && (
                <Button
                  variant="ghost"
                  className="justify-start gap-2 h-9"
                  onClick={(e) => {
                    e.stopPropagation();
                    onDownload();
                  }}
                >
                  <Download className="h-4 w-4" />
                  {t("download")}
                </Button>
              )}
              {onCopy && (
                <Button
                  variant="ghost"
                  className="justify-start gap-2 h-9"
                  onClick={(e) => {
                    e.stopPropagation();
                    onCopy();
                  }}
                >
                  <Copy className="h-4 w-4" />
                  {t("copy_image")}
                </Button>
              )}
              {canDelete && (
                <Button
                  variant="ghost"
                  className="justify-start gap-2 h-9 text-destructive hover:text-destructive hover:bg-destructive/10"
                  onClick={(e) => {
                    e.stopPropagation();
                    onDelete();
                  }}
                >
                  <Trash2 className="h-4 w-4" />
                  {t("delete_message")}
                </Button>
              )}
            </div>
          </PopoverContent>
        </Popover>
      )}
    </div>
  );
}
