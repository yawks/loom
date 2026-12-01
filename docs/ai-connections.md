# AI connections

The **AI** (sparkles) button at the end of a message's hover toolbar opens an
editable preview. Choose an action or enter an instruction, check the text, then
open the destination application. Available on bubble and IRC messages, thread
replies, and media action bars when the message has text.

Two destinations are available in the preview's destination selector:

- **Claude Desktop**: a new chat via `claude://claude.ai/new?q=...`.
- **Claude Code (Desktop)**: a new Code session in Claude Desktop via
  `claude://code/new?q=...` (not the terminal CLI).

Claude Desktop must be installed, with Code available for the second
destination. No working folder is supplied by Loom; choose your project in
Claude Code as needed. The prompt is
prefilled, **not submitted**; the user reviews and sends it there. Loom does not
retrieve the answer. OS launch success does not confirm that Claude displayed
or submitted the prompt.

## Settings and privacy

**Settings → AI connections** shows the applications side by side, enables or
disables each one, and lets you select the default destination for the AI button.
The default is saved locally and can still be overridden in each message preview.
Disabling/removing it falls back to the first enabled application.
The settings also edit, add, delete or restore instruction presets. Settings are stored locally, following
Loom's frontend preference pattern. No API key or extra account is required.

Only the selected message's canonical body is included. The quoted message is
opt-in; attachments, internal IDs, other conversation messages and provider
payloads are excluded. Both the instruction and selected body are editable.
The full outgoing prompt can be inspected before opening the application.
Message previews are transient and are not saved with integration preferences.
The OS and destination application necessarily receive the selected text in a
URL; it is not a private local-only AI execution environment.

The complete prompt is limited to **12,000 UTF-16 code units** (including
instructions and delimiters), conservatively below Claude's documented
approximate 14,000-character limit. The UI and backend both reject oversized
prompts rather than silently truncating them.

## Architecture

- `pkg/integrations`: destination catalog, validation, URL encoding, OS launch.
- `app_ai_connections.go`: Wails methods and generated frontend bindings.
- `frontend/src/lib/aiStore.ts`: transient selection and persisted preferences.
- `AIMessageDialog`: one global dialog, independent of hover and virtualization.
- `AIConnectionsSettings`: generic connection and preset configuration.

Destination IDs and URL protocols are interpreted only in the backend.
Adding a destination requires implementing its handoff and declaring its limit
in the backend catalog; frontend message logic stays provider-neutral.
No arbitrary shell commands or user-supplied URL templates are executed.

## Verification

```sh
go test ./pkg/integrations
cd frontend
node --experimental-strip-types --test tests/aiPrompt.test.ts
npm run build
```

For an isolated UI smoke test, run Vite (`npm run dev`) and open
`/tests/aiConnections.html`. This fixture uses a fake destination: it captures
handoffs in `window.aiTestCalls` without launching any application. Set
`window.aiTestState.fail = true` to exercise launch errors. Use a separate Vite
port/origin to keep fixture preferences apart from your normal development app.

Manual smoke test with Claude Desktop installed:

1. Hover a text message in each layout and a thread reply; click AI.
2. Select a preset, edit the instruction and text, inspect the full preview.
3. If a quote exists, verify it is absent until explicitly included.
4. Open Claude; verify accents, emoji, newlines and `&`, `+`, `#` survive.
5. Confirm the composer is prefilled but no prompt is automatically sent.
   Repeat with **Claude Code (Desktop)** and verify the Code composer opens,
   rather than a regular chat.
6. Cancel a preview: no application should launch.
7. Exceed the limit: opening must be disabled and no text silently removed.
8. Disable the connection; opening must be unavailable. Re-enable it.
9. Add/edit/delete a preset, reopen Loom and verify settings persist.
10. With no registered application handler, verify an actionable error is shown
    and the preview remains available to retry or copy manually.

Reference: <https://support.claude.com/en/articles/14729294-open-claude-desktop-with-a-link>
