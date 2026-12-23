import { useEffect } from "react";
import { ChatLayout } from "@/components/ChatLayout";
import { focusManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useAppStore } from "@/lib/store";
import i18n from "@/i18n";
import "./App.css";
import { useSystemNotifications } from "@/hooks/useSystemNotifications";
import { CaptureProtectionProvider } from "@/components/CaptureProtection";
import { EventsOn } from "../wailsjs/runtime/runtime";
import { IsWindowActive } from "../wailsjs/go/main/App";
import { watchQueryActivity } from "@/lib/queryActivity";
import { applyAccentColor } from "@/lib/accentColor";
import { AIMessageDialog } from "@/components/AIMessageDialog";

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      // Conversations are frequently revisited, but keeping every inactive
      // history in memory for the whole session is unnecessarily expensive.
      staleTime: 30_000,
      gcTime: 2 * 60_000,
      refetchOnWindowFocus: false,
    },
  },
});

focusManager.setEventListener((focused) => watchQueryActivity(
  focused, EventsOn, IsWindowActive,
));

function AppContent() {
  useSystemNotifications();
  const theme = useAppStore((state) => state.theme);
  const accentColor = useAppStore((state) => state.accentColor);
  const language = useAppStore((state) => state.language);
  const fontSize = useAppStore((state) => state.fontSize);

  useEffect(() => {
    if (!import.meta.env.DEV || typeof performance.clearMeasures !== "function") return;

    // React's development build records User Timing measures for renders.
    // WebKit keeps those entries indefinitely, which can retain gigabytes in a
    // long-running `wails dev` session. They are diagnostic data only and are
    // not used by Loom, so keep the timeline bounded between inspections.
    const clearReactPerformanceEntries = () => {
      performance.clearMeasures();
      performance.clearMarks();
    };
    const interval = window.setInterval(clearReactPerformanceEntries, 15_000);

    return () => window.clearInterval(interval);
  }, []);

  useEffect(() => {
    const root = document.documentElement;
    const applyTheme = (isDark: boolean) => {
      root.classList.toggle("dark", isDark);
      applyAccentColor(root, accentColor, isDark);
    };

    if (theme === "system") {
      const mq = globalThis.matchMedia("(prefers-color-scheme: dark)");
      applyTheme(mq.matches);
      const handler = (e: MediaQueryListEvent) => applyTheme(e.matches);
      mq.addEventListener("change", handler);
      return () => mq.removeEventListener("change", handler);
    } else {
      applyTheme(theme === "dark");
    }
  }, [theme, accentColor]);

  useEffect(() => {
    // Initialize language on mount
    if (i18n.language !== language) {
      i18n.changeLanguage(language);
    }
  }, [language]);

  useEffect(() => {
    // Apply font size to document
    const root = document.documentElement;
    root.style.fontSize = `${fontSize}%`;
  }, [fontSize]);

  return (
    <main className="h-screen overflow-hidden">
      <CaptureProtectionProvider><ChatLayout /><AIMessageDialog /></CaptureProtectionProvider>
    </main>
  );
}

function App() {
  return (
    <QueryClientProvider client={queryClient}>
      <AppContent />
    </QueryClientProvider>
  );
}

export default App;
