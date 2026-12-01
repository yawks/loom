// Isolated browser fixture: no messaging account and no external application.
// Run Vite, then visit /tests/aiConnections.html. Calls are captured, not sent.
import { createRoot } from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import "../src/i18n";
import i18n from "../src/i18n";
import "../src/App.css";
import { MessageActions } from "../src/components/MessageActions";
import { AIConnectionsSettings } from "../src/components/AIConnectionsSettings";
import { AIMessageDialog } from "../src/components/AIMessageDialog";
import { useAIStore } from "../src/lib/aiStore";

const calls: { id: string; prompt: string }[] = [];
const state = { fail: false };
Object.assign(window, {
  aiTestCalls: calls,
  aiTestState: state,
  go: { main: { App: {
    GetAIConnections: async () => [
      { id: "test-connection", name: "Test AI", maxPromptChars: 12000 },
      { id: "test-code", name: "Test Code", maxPromptChars: 12000 },
    ],
    OpenAIConnection: async (id: string, prompt: string) => {
      if (state.fail) throw new Error("Test: application not installed");
      calls.push({ id, prompt });
    },
  } } },
});
void i18n.changeLanguage("en");
useAIStore.setState({ message: null });
createRoot(document.getElementById("root")!).render(
  <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <div className="p-8">
      <MessageActions aiMessage={{ body: "Bonjour 👋\nJeudi à 14 h ? & q=test", quotedBody: "Citation privée" }}
        isFromMe={false} hasAttachments={false} onEdit={() => {}} onDelete={() => {}} />
      <AIConnectionsSettings />
      <AIMessageDialog />
    </div>
  </QueryClientProvider>,
);
