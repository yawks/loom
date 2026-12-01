import { Plus, Trash2 } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Button } from "@/components/ui/button";
import { useAIActions, useAIConnections } from "@/hooks/useAIConnections";
import { useAIStore } from "@/lib/aiStore";
import { selectAIConnection, type AIAction } from "@/lib/aiPrompt";

export function AIConnectionsSettings() {
  const { t } = useTranslation();
  const connections = useAIConnections();
  const disabled = useAIStore((state) => state.disabledConnections);
  const setEnabled = useAIStore((state) => state.setConnectionEnabled);
  const defaultConnectionId = useAIStore((state) => state.defaultConnectionId);
  const setDefaultConnectionId = useAIStore((state) => state.setDefaultConnectionId);
  const setActions = useAIStore((state) => state.setActions);
  const actions = useAIActions();
  const defaultConnection = selectAIConnection(connections.data ?? [], disabled, defaultConnectionId);
  const update = (id: string, patch: Partial<AIAction>) =>
    setActions(actions.map((action) => action.id === id ? { ...action, ...patch } : action));

  return (
    <div className="flex-1 min-h-0 overflow-y-auto p-6 space-y-6 text-left">
      <div>
        <h2 className="font-semibold">{t("ai_connections")}</h2>
        <p className="text-sm text-muted-foreground mt-2">{t("ai_connections_description")}</p>
      </div>
      {connections.isPending && <p role="status">{t("ai_loading")}</p>}
      {connections.isError && <p role="alert" className="text-destructive">{t("ai_load_error")} <Button variant="outline" onClick={() => void connections.refetch()}>{t("ai_retry")}</Button></p>}
      <section className="space-y-3" aria-label={t("ai_available_connections")}>
        <div className="flex items-center justify-between gap-2">
          <h3 className="font-semibold">{t("ai_available_connections")}</h3>
          <Button variant="ghost" size="sm" disabled={connections.isFetching} onClick={() => void connections.refetch()}>{t("ai_refresh_connections")}</Button>
        </div>
        <p className="text-sm text-muted-foreground">{t("ai_default_connection_description")}</p>
        <div className="grid gap-3 sm:grid-cols-2">
          {connections.data?.map((connection) => (
            <div key={connection.id} className="rounded-lg border p-4 space-y-4">
              <label className="flex items-start gap-3">
                <input type="checkbox" className="mt-1" checked={!disabled.includes(connection.id)}
                  aria-label={t("ai_enable_connection", { name: connection.name })}
                  onChange={(event) => setEnabled(connection.id, event.target.checked)} />
                <span>
                  <span className="font-medium">{connection.name}</span>
                  <span className="block text-xs text-muted-foreground mt-1">{t("ai_connection_limit", { count: connection.maxPromptChars })}</span>
                </span>
              </label>
              <label className="flex items-center gap-2 text-sm">
                <input type="radio" name="ai-default-connection" value={connection.id}
                  aria-label={t("ai_use_connection_by_default", { name: connection.name })}
                  disabled={disabled.includes(connection.id)}
                  checked={defaultConnection?.id === connection.id}
                  onChange={() => setDefaultConnectionId(connection.id)} />
                {t("ai_default_connection")}
              </label>
            </div>
          ))}
        </div>
      </section>
      <section className="space-y-4">
        <h3 className="font-semibold">{t("ai_custom_actions")}</h3>
        {actions.map((action) => (
          <div key={action.id} className="rounded-lg border p-4 space-y-3">
            <div className="flex gap-2">
              <input aria-label={t("ai_action_name")} className="flex-1 min-w-0 rounded-md border bg-background p-2 text-sm"
                value={action.name} onChange={(event) => update(action.id, { name: event.target.value })} />
              <Button variant="ghost" size="icon" aria-label={t("ai_delete_action")}
                onClick={() => setActions(actions.filter((item) => item.id !== action.id))}><Trash2 className="h-4 w-4" /></Button>
            </div>
            <textarea aria-label={t("ai_instruction")} rows={3} className="w-full rounded-md border bg-background p-2 text-sm"
              value={action.instruction} onChange={(event) => update(action.id, { instruction: event.target.value })} />
          </div>
        ))}
        <div className="flex gap-2">
          <Button variant="outline" onClick={() => setActions([...actions, { id: crypto.randomUUID(), name: t("ai_new_action"), instruction: "" }])}>
            <Plus className="mr-2 h-4 w-4" />{t("ai_add_action")}
          </Button>
          <Button variant="ghost" onClick={() => setActions(null)}>{t("ai_reset_actions")}</Button>
        </div>
        <p className="text-xs text-muted-foreground">{t("ai_settings_saved")}</p>
      </section>
    </div>
  );
}
