import { useQuery } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { GetAIConnections } from "../../wailsjs/go/main/App";
import { useAIStore } from "@/lib/aiStore";

export function useAIConnections() {
  return useQuery({
    queryKey: ["ai-connections"],
    queryFn: GetAIConnections,
    staleTime: Infinity,
    refetchOnMount: "always",
  });
}

export function useAIActions() {
  const { t } = useTranslation();
  const actions = useAIStore((state) => state.actions);
  return actions ?? ["reply", "summarize", "tasks"].map((id) => ({
    id,
    name: t(`ai_action_${id}`),
    instruction: t(`ai_prompt_${id}`),
  }));
}
