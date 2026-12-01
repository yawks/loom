import { create } from "zustand";
import { persist } from "zustand/middleware";
import { validateAIActions, type AIAction, type AIMessageText } from "./aiPrompt";

interface AIState {
  // Message text is transient and deliberately excluded from persisted settings.
  message: AIMessageText | null;
  setMessage: (message: AIMessageText | null) => void;
  disabledConnections: string[];
  setConnectionEnabled: (id: string, enabled: boolean) => void;
  defaultConnectionId: string;
  setDefaultConnectionId: (id: string) => void;
  actions: AIAction[] | null;
  setActions: (actions: AIAction[] | null) => void;
}

export const useAIStore = create<AIState>()(persist((set) => ({
  message: null,
  setMessage: (message) => set({ message }),
  disabledConnections: [],
  setConnectionEnabled: (id, enabled) => set((state) => ({
    disabledConnections: enabled
      ? state.disabledConnections.filter((item) => item !== id)
      : [...new Set([...state.disabledConnections, id])],
    defaultConnectionId: !enabled && state.defaultConnectionId === id ? "" : state.defaultConnectionId,
  })),
  defaultConnectionId: "",
  setDefaultConnectionId: (defaultConnectionId) => set({ defaultConnectionId }),
  actions: null,
  setActions: (actions) => set({ actions }),
}), {
  name: "loom_ai_settings",
  partialize: ({ disabledConnections, defaultConnectionId, actions }) => ({ disabledConnections, defaultConnectionId, actions }),
  merge: (persisted, current) => {
    const saved = persisted as Partial<AIState> | null;
    return {
      ...current,
      actions: validateAIActions(saved?.actions),
      defaultConnectionId: typeof saved?.defaultConnectionId === "string" ? saved.defaultConnectionId : "",
      disabledConnections: Array.isArray(saved?.disabledConnections)
        ? saved.disabledConnections.filter((id): id is string => typeof id === "string") : [],
    };
  },
}));
