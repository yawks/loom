import { useState } from "react";
import { useTranslation } from "react-i18next";
import { OpenAIConnection } from "../../wailsjs/go/main/App";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { useAIActions, useAIConnections } from "@/hooks/useAIConnections";
import { useAIStore } from "@/lib/aiStore";
import { buildAIPrompt, selectAIConnection, type AIMessageText } from "@/lib/aiPrompt";

// Mounted once outside virtualized messages: scrolling or leaving the hover
// toolbar cannot close the preview or lose an in-progress instruction.
export function AIMessageDialog() {
  const message = useAIStore((state) => state.message);
  return message ? <AIMessagePreview message={message} /> : null;
}

function AIMessagePreview({ message }: { message: AIMessageText }) {
  const { t } = useTranslation();
  const connections = useAIConnections();
  const disabled = useAIStore((state) => state.disabledConnections);
  const defaultConnectionId = useAIStore((state) => state.defaultConnectionId);
  const close = useAIStore((state) => state.setMessage);
  const actions = useAIActions();
  const available = (connections.data ?? []).filter((connection) => !disabled.includes(connection.id));
  const [connectionId, setConnectionId] = useState("");
  const connection = selectAIConnection(connections.data ?? [], disabled, defaultConnectionId, connectionId);
  const [actionId, setActionId] = useState("custom");
  const [instruction, setInstruction] = useState("");
  const [text, setText] = useState(message.body);
  const [includeQuote, setIncludeQuote] = useState(false);
  const [opening, setOpening] = useState(false);
  const [error, setError] = useState("");
  const prompt = buildAIPrompt(instruction, text, includeQuote ? message.quotedBody : "");
  const tooLong = Boolean(connection && prompt.length > connection.maxPromptChars);

  const open = async () => {
    if (!connection || !instruction.trim() || !text.trim() || tooLong || opening) return;
    setOpening(true);
    setError("");
    try {
      await OpenAIConnection(connection.id, prompt);
      close(null);
    } catch (err) {
      // Do not log prompts or URLs, including on failure.
      setError(`${t("ai_open_error")} ${String(err)}`);
    } finally {
      setOpening(false);
    }
  };

  return (
    <Dialog open onOpenChange={(isOpen) => { if (!isOpen && !opening) close(null); }}>
      <DialogContent className="max-w-2xl max-h-[90vh] overflow-y-auto" onClick={(event) => event.stopPropagation()}>
        <DialogHeader>
          <DialogTitle>{t("ai_message")}</DialogTitle>
          <DialogDescription>{t("ai_handoff_notice")}</DialogDescription>
        </DialogHeader>
        {connections.isPending && <p role="status">{t("ai_loading")}</p>}
        {connections.isError && <p role="alert">{t("ai_load_error")} <Button variant="outline" onClick={() => void connections.refetch()}>{t("ai_retry")}</Button></p>}
        {connections.isSuccess && !available.length && <p role="alert">{t("ai_no_connections")}</p>}
        <label className="space-y-1 text-sm">{t("ai_destination")}
          <select className="w-full rounded-md border bg-background p-2" value={connection?.id ?? ""} onChange={(event) => setConnectionId(event.target.value)}>
            {available.map((item) => <option key={item.id} value={item.id}>{item.name}</option>)}
          </select>
        </label>
        <label className="space-y-1 text-sm">{t("ai_action")}
          <select className="w-full rounded-md border bg-background p-2" value={actionId} onChange={(event) => {
            setActionId(event.target.value);
            setInstruction(actions.find((item) => item.id === event.target.value)?.instruction ?? "");
          }}>
            <option value="custom">{t("ai_custom_instruction")}</option>
            {actions.map((action) => <option key={action.id} value={action.id}>{action.name || t("ai_new_action")}</option>)}
          </select>
        </label>
        <label className="space-y-1 text-sm">{t("ai_instruction")}
          <textarea autoFocus rows={3} className="w-full rounded-md border bg-background p-2" value={instruction} onChange={(event) => setInstruction(event.target.value)} />
        </label>
        <label className="space-y-1 text-sm">{t("ai_message_text")}
          <textarea rows={5} className="w-full rounded-md border bg-background p-2" value={text} onChange={(event) => setText(event.target.value)} />
        </label>
        {message.quotedBody?.trim() && (
          <div className="space-y-2">
            <label className="flex items-center gap-2 text-sm">
              <input type="checkbox" checked={includeQuote} onChange={(event) => setIncludeQuote(event.target.checked)} />{t("ai_include_quote")}
            </label>
            {includeQuote && <pre className="whitespace-pre-wrap break-words rounded border p-2 text-xs max-h-32 overflow-y-auto">{message.quotedBody}</pre>}
          </div>
        )}
        <details className="text-sm">
          <summary className="cursor-pointer">{t("ai_full_preview")}</summary>
          <pre className="mt-2 whitespace-pre-wrap break-words rounded border p-3 text-xs max-h-48 overflow-y-auto">{prompt}</pre>
        </details>
        <p className={tooLong ? "text-sm text-destructive" : "text-xs text-muted-foreground"} role={tooLong ? "alert" : undefined}>
          {connection && t("ai_character_count", { count: prompt.length, max: connection.maxPromptChars })}
          {tooLong && ` ${t("ai_too_long")}`}
        </p>
        {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
        <div className="flex justify-end gap-2">
          <Button variant="outline" disabled={opening} onClick={() => close(null)}>{t("cancel")}</Button>
          <Button disabled={!connection || !instruction.trim() || !text.trim() || tooLong || opening} onClick={() => void open()}>
            {opening ? t("ai_opening") : t("ai_open_in", { name: connection?.name ?? "…" })}
          </Button>
        </div>
      </DialogContent>
    </Dialog>
  );
}
