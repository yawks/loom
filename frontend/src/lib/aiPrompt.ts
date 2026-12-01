// Only canonical, explicitly selected text is included. No attachment paths,
// remote IDs, credentials, other messages, or provider payloads are exported.
export interface AIMessageText {
  body: string;
  quotedBody?: string;
}

export interface AIAction {
  id: string;
  name: string;
  instruction: string;
}

// Prefer an explicit preview selection, then the saved default. Stale or
// disabled destinations fall back to the first enabled catalog entry.
export function selectAIConnection<T extends { id: string }>(
  connections: readonly T[], disabled: readonly string[], preferredId: string, selectedId = "",
): T | undefined {
  const available = connections.filter((connection) => !disabled.includes(connection.id));
  return available.find((connection) => connection.id === selectedId)
    ?? available.find((connection) => connection.id === preferredId)
    ?? available[0];
}

export function buildAIPrompt(instruction: string, message: string, quotedText = ""): string {
  const sections = [instruction.trim()];
  if (quotedText.trim()) sections.push(`<quoted-message>\n${quotedText}\n</quoted-message>`);
  sections.push(`<message>\n${message}\n</message>`);
  return sections.join("\n\n");
}

export function validateAIActions(value: unknown): AIAction[] | null {
  if (!Array.isArray(value)) return null;
  const ids = new Set<string>();
  const actions: AIAction[] = [];
  for (const action of value) {
    if (!action || typeof action.id !== "string" || !action.id || ids.has(action.id)
      || typeof action.name !== "string" || typeof action.instruction !== "string") return null;
    ids.add(action.id);
    actions.push({ id: action.id, name: action.name, instruction: action.instruction });
  }
  return actions;
}
