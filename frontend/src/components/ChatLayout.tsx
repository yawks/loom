import {
  ResizableHandle,
  ResizablePanel,
  ResizablePanelGroup,
} from "@/components/ui/resizable";
import { Suspense, useCallback, useEffect, useState } from "react";

import { AvatarModal } from "./AvatarModal";
import conversationIcon from "@/assets/conversation.svg";
import { clearAttachmentCache } from "./MessageAttachments";
import { Button } from "@/components/ui/button";
import { ContactList } from "./ContactList";
import { ContactProfileDialog } from "./ContactProfileDialog";
import { ContactListSkeleton } from "@/components/ContactListSkeleton";
import { ConversationDetailsView } from "./ConversationDetailsView";
import { ConversationDetailsViewSkeleton } from "./ConversationDetailsViewSkeleton";
import { EventsOn, WindowToggleMaximise } from "../../wailsjs/runtime/runtime";
import { GetConfig, GetConfiguredProviders } from "../../wailsjs/go/main/App";
import { fetchMetaContacts } from "@/lib/metaContacts";
import { MessageList } from "./MessageList";
import { MessageListSkeleton } from "@/components/MessageListSkeleton";
import { ProviderFilterBar } from "./ProviderFilterBar";
import { SearchModal } from "./SearchModal";
import { SettingsModal, type SettingsSection } from "./SettingsModal";
import { ThreadView } from "./ThreadView";
import { useAppStore } from "@/lib/store";
import { useKeyboardShortcuts } from "@/hooks/useKeyboardShortcuts";
import { useMessageEvents } from "@/hooks/useMessageEvents";
import { useMessageReadStore } from "@/lib/messageReadStore";
import { useSystemTrayBadge } from "@/hooks/useSystemTrayBadge";
import { useTranslation } from "react-i18next";

export function ChatLayout() {
  const { t } = useTranslation();
  useMessageEvents();
  useKeyboardShortcuts();
  useSystemTrayBadge();
  const selectedContactProfile = useAppStore((state) => state.selectedContactProfile);
  const setSelectedContactProfile = useAppStore((state) => state.setSelectedContactProfile);

  const selectedContact = useAppStore((state) => state.selectedContact);
  const setSelectedContact = useAppStore((state) => state.setSelectedContact);
  const showThreads = useAppStore((state) => state.showThreads);
  const setShowThreads = useAppStore((state) => state.setShowThreads);
  const setSelectedThreadId = useAppStore((state) => state.setSelectedThreadId);
  const showConversationDetails = useAppStore(
    (state) => state.showConversationDetails
  );
  const [showOnboarding, setShowOnboarding] = useState(false);
  const [isSearchOpen, setIsSearchOpen] = useState(false);
  const [isSettingsOpen, setIsSettingsOpen] = useState(false);
  const [settingsSection, setSettingsSection] = useState<SettingsSection>("general");
  const [isSyncing, setIsSyncing] = useState(false);

  const checkProviders = useCallback(async () => {
    try {
      const providers = await GetConfiguredProviders();
      const hasConfiguredProviders = providers && providers.length > 0;
      setShowOnboarding(!hasConfiguredProviders && !isSyncing);
    } catch (error) {
      console.error("Failed to check providers:", error);
      setShowOnboarding(false);
    }
  }, [isSyncing]);

  useEffect(() => {
    checkProviders();
    void (async () => {
      const config = await GetConfig();
      if (config?.mockMode) {
        const contacts = await fetchMetaContacts();
        if (contacts?.length > 0) {
          setSelectedContact(contacts[0], true);
        }
        const unreadConversation = contacts?.[1]?.linkedAccounts?.[0]?.conversationId;
        if (unreadConversation) {
          useMessageReadStore.getState().seedMockUnread(
            unreadConversation,
            ["mock-emma-01", "mock-emma-02"]
          );
        }
      }
    })();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // ⌘K / Ctrl+K search shortcut
  useEffect(() => {
    if (showOnboarding) return;
    const handleKeyDown = (e: KeyboardEvent) => {
      const isMac = navigator.platform.toUpperCase().includes("MAC");
      if ((isMac ? e.metaKey : e.ctrlKey) && e.key === "k") {
        e.preventDefault();
        setIsSearchOpen((previous) => !previous);
      }
    };
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [showOnboarding]);

  useEffect(() => {
    const clearMediaMemory = () => clearAttachmentCache();
    window.addEventListener("blur", clearMediaMemory);
    window.addEventListener("pagehide", clearMediaMemory);
    return () => {
      window.removeEventListener("blur", clearMediaMemory);
      window.removeEventListener("pagehide", clearMediaMemory);
    };
  }, []);

  useEffect(() => {
    let timeoutId: ReturnType<typeof setTimeout> | null = null;
    const unsubscribe = EventsOn("contacts-refresh", () => {
      if (timeoutId) clearTimeout(timeoutId);
      timeoutId = setTimeout(() => {
        checkProviders();
      }, 2000);
    });
    return () => {
      if (timeoutId) clearTimeout(timeoutId);
      if (unsubscribe) unsubscribe();
    };
  }, [checkProviders]);

  useEffect(() => {
    const unsubscribe = EventsOn("sync-status", (statusJSON: string) => {
      try {
        const status = JSON.parse(statusJSON);
        const isActiveSync =
          status.Status === "fetching_contacts" ||
          status.Status === "fetching_history" ||
          status.Status === "fetching_avatars";
        setIsSyncing(isActiveSync);
        if (status.Status === "completed" || status.Status === "error") {
          setTimeout(async () => {
            setIsSyncing(false);
            await checkProviders();
          }, 2000);
        }
      } catch (error) {
        console.error("Failed to parse sync status:", error);
      }
    });
    return () => {
      if (unsubscribe) unsubscribe();
    };
  }, [checkProviders]);

  const handleSettingsOpenChange = async (open: boolean) => {
    setIsSettingsOpen(open);
    if (!open) {
      setIsSyncing(true);
      setTimeout(async () => {
        await checkProviders();
      }, 1000);
    }
  };

  const handleConfigureProvider = () => {
    setSettingsSection("providers");
    setIsSettingsOpen(true);
  };

  const shouldShowThreadsOverlay = showThreads;
  const shouldShowDetailsPanel =
    showConversationDetails && selectedContact !== null;

  const handleCloseThread = () => {
    setShowThreads(false);
    setSelectedThreadId(null);
  };

  const getMessagesPanelSize = () => {
    if (shouldShowDetailsPanel) return 50;
    return 75;
  };

  return (
    <div className="flex flex-col h-screen">
      {/* macOS title bar drag area */}
      <div
        className="h-[44px] bg-sidebar-rail shrink-0"
        style={{ "--wails-draggable": "drag" } as React.CSSProperties}
        onDoubleClick={(event) => {
          if (event.target === event.currentTarget) WindowToggleMaximise();
        }}
      />

      {showOnboarding ? (
        <div className="flex-1 flex items-center justify-center bg-background">
          <div className="max-w-md mx-auto p-8 text-center space-y-6">
            <div className="flex items-center justify-center mb-6">
              <div className="rounded-full bg-primary/10 p-2">
                <img src="/appicon.png" alt="Loom" className="h-16 w-16" />
              </div>
            </div>
            <div className="space-y-3">
              <h1 className="text-3xl font-bold tracking-tight">
                {t("onboarding_welcome_title")}
              </h1>
              <p className="text-lg text-muted-foreground leading-relaxed">
                {t("onboarding_welcome_description")}
              </p>
            </div>
            <div className="pt-4">
              <Button
                onClick={handleConfigureProvider}
                size="lg"
                className="w-full sm:w-auto"
              >
                {t("onboarding_configure_button")}
              </Button>
            </div>
          </div>
        </div>
      ) : (
        <>
          <div className="chat-layout__body flex flex-1 min-h-0 bg-sidebar-rail">
            {/* Column 1: Icon rail */}
            <ProviderFilterBar
              onOpenSettings={() => {
                setSettingsSection("general");
                setIsSettingsOpen(true);
              }}
            />

            {/* Columns 2+3: Sidebar + Messages */}
            <ResizablePanelGroup
              direction="horizontal"
              className="chat-layout__panels flex-1 pb-2 pr-2"
            >
              <ResizablePanel
                id="contacts-panel"
                className="chat-layout__contacts-panel rounded-xl border border-sidebar-border bg-sidebar"
                defaultSize={22}
                minSize={15}
              >
                <Suspense fallback={<ContactListSkeleton />}>
                  <ContactList onOpenSearch={() => setIsSearchOpen(true)} />
                </Suspense>
              </ResizablePanel>
              <ResizableHandle withHandle className="chat-layout__resize-handle w-2 bg-transparent" />
              <ResizablePanel
                id="messages-panel"
                className="chat-layout__messages-panel rounded-xl border border-sidebar-border bg-background"
                defaultSize={getMessagesPanelSize()}
                minSize={30}
              >
                {/* Relative container so the thread overlay can be absolute-positioned */}
                <div className="relative h-full overflow-hidden">
                  <Suspense fallback={<MessageListSkeleton />}>
                    {selectedContact ? (
                      <MessageList selectedConversation={selectedContact} />
                    ) : (
                      <div className="h-full flex flex-col items-center justify-center text-muted-foreground">
                        <img
                          src={conversationIcon}
                          className="h-16 w-16 mb-4 opacity-50"
                          alt="Conversation icon"
                        />
                        <p className="text-xl font-medium">
                          {t("select_a_conversation")}
                        </p>
                      </div>
                    )}
                  </Suspense>

                  {/* Thread overlay — slides in from the right over the messages area */}
                  {shouldShowThreadsOverlay && (
                    <>
                      {/* Dim backdrop — click or Escape to close */}
                      <button
                        className="absolute inset-0 bg-black/25 z-10 cursor-default border-0 p-0"
                        aria-label={t("close_thread") || "Close thread"}
                        onClick={handleCloseThread}
                        onKeyDown={(e) => e.key === "Escape" && handleCloseThread()}
                      />
                      {/* Thread panel */}
                      <div className="thread-panel-enter absolute inset-y-0 right-0 z-20 w-[560px] max-w-[90%] flex flex-col bg-background shadow-2xl border-l overflow-hidden">
                        <ThreadView />
                      </div>
                    </>
                  )}
                </div>
              </ResizablePanel>
              {shouldShowDetailsPanel && (
                <>
                  <ResizableHandle withHandle className="chat-layout__resize-handle w-2 bg-transparent" />
                  <ResizablePanel
                    id="details-panel"
                    className="chat-layout__details-panel rounded-xl border border-sidebar-border bg-sidebar-right"
                    defaultSize={25}
                    minSize={15}
                  >
                    <Suspense fallback={<ConversationDetailsViewSkeleton />}>
                      <ConversationDetailsView
                        selectedConversation={selectedContact!}
                      />
                    </Suspense>
                  </ResizablePanel>
                </>
              )}
            </ResizablePanelGroup>
          </div>
        </>
      )}

      <SettingsModal
        key={settingsSection}
        open={isSettingsOpen}
        onOpenChange={handleSettingsOpenChange}
        initialSection={settingsSection}
      />
      <SearchModal open={isSearchOpen} onOpenChange={setIsSearchOpen} />
      <AvatarModal />
      <ContactProfileDialog
        conversationId={selectedContactProfile?.conversationId || ""}
        participant={selectedContactProfile}
        onClose={() => setSelectedContactProfile(null)}
      />
    </div>
  );
}
