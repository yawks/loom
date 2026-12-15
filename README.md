# Loom — Unified Messaging Desktop App

> **Note:** This is a vibecoded project — built fast, iterated freely, and shaped by experimentation rather than a formal spec.

Loom is a desktop application that brings multiple messaging services into a single interface. Connect WhatsApp, Slack, Microsoft Teams, Google Chat, Google Messages, and Delta Chat, and manage all your conversations from one place. Loom focuses on text messaging and **does not support making or receiving audio calls**.

---

## How it works

Loom runs entirely on your machine. There is **no Loom-hosted intermediate server** — unlike bridge-based approaches (such as a Matrix homeserver), the app connects directly to each messaging service using their native protocols or APIs. Each service still uses its own infrastructure: Delta Chat, for example, transports encrypted messages through its configured chatmail relays.

When you add a new account, Loom fetches recent messages to give you immediate context. Delta Chat instead restores the history included in your existing profile backup, without the usual lookback limit. On subsequent launches, Loom picks up where it left off, subject to each service's history availability and retention limits.

---

## Screenshots

| Dark theme | Light theme |
|---|---|
| ![Loom dark theme](pictures/loom-black-theme.png) | ![Loom light theme](pictures/loom-light-theme.png) |
| ![Thread — dark theme](pictures/loom-thread-black-theme.png) | ![Thread — light theme](pictures/loom-thread-light-theme.png) |

---

## Supported providers

| Feature | WhatsApp | Slack | Teams | Google Chat | Google Messages | Delta Chat |
|---|:---:|:---:|:---:|:---:|:---:|:---:|
| Send / receive messages | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Threads / replies | — | ✓ | ✓ | ✓ | — | Quoted replies⁴ |
| Reactions | ✓ | ✓ | ✓ | ✓ | ✓ | — |
| Custom emoji | — | ✓ | — | — | — | — |
| Typing indicator | ✓ | ✓ | ✓ | — | — | — |
| Group / channel management | ✓ | ✓ | ✓ | ✓ | — | — |
| Edit message | ✓ | ✓ | ✓ | ✓ | — | ✓ |
| Delete message | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| File attachments & inline media | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Shared locations | ✓¹ | — | — | — | — | — |
| Read receipts | ✓ | — | ✓ | — | ✓³ | Send only⁵ |
| Contact presence | ✓ | ✓ | ✓ | — | — | — |
| Pinned messages | Personal | Shared | Shared | Preview² | — | — |
| Pin / mute conversations | ✓ | — | — | — | — | — |
| QR code authentication | ✓ | — | — | — | — | — |

**Teams — authentication:** uses Microsoft's browser-based device-code flow. Loom opens a browser, fills in the temporary code and lets Microsoft handle credentials, MFA and Conditional Access. Passwords and browser cookies are not stored by Loom.

**Teams — presence:** available for one-to-one conversations, refreshed approximately once per minute. Loom also reconnects the event stream and syncs missed messages after the computer resumes from sleep.

**Teams — typing indicators:** supported in both directions. Loom displays
typing events received from one-to-one and group conversations, automatically
expires stale indicators, and sends periodically refreshed typing notifications
to Teams while the local composer contains text. The notification is cleared
when the composer is emptied, the message is sent, or the user changes
conversation.

**Google Messages — media:** attachments sent or received on the paired phone
are downloaded into Loom's private per-account cache. Loom handles full media,
inline media, and thumbnail-first updates. When Google initially exposes only a
thumbnail, Loom displays it immediately, requests the full-size file, and
updates the message when the complete attachment becomes available.

**Google Messages — read receipts:** opening a conversation in Loom advances
the Google Messages read marker. For outgoing messages, Loom maps Google's
`OUTGOING_DELIVERED` and `OUTGOING_DISPLAYED` updates to delivered and read
states, persists them locally, and updates the message status in real time.
Displayed/read confirmation depends on RCS and on the remote participant's read
receipt settings. Google exposes an aggregate conversation status rather than
per-participant receipts for RCS groups.

¹ WhatsApp locations use an embedded OpenStreetMap preview. Static positions
and live-location updates are displayed; opening the card shows the coordinates
on OpenStreetMap.

### Known WhatsApp message-format limitations

Loom currently handles WhatsApp text, standard media and files, contact cards,
static and live locations, reactions, replies, edits, deletions, and supported
call records. The following user-visible WhatsApp formats are not yet rendered
with their native content:

- polls and poll votes;
- circular video messages (PTV);
- group invitations;
- button, list, and interactive-message responses;
- WhatsApp Business products, orders, payments, and invoices;
- events and scheduled-call invitations;
- Lottie stickers and some newly introduced WhatsApp containers.

Unsupported formats may appear as an empty message if WhatsApp does not provide
a text fallback. History sync can only recover them when WhatsApp sends the
original payload again.

² Google Chat message pins use a Google Workspace Developer Preview API. They
only work for accounts enrolled in the Developer Preview Program with a
registered Google Cloud project; a standard Google Chat account will not expose
the endpoint.

³ Google Messages read confirmation is available when Google reports the RCS
message as displayed; SMS/MMS conversations do not provide the same read state.

⁴ Delta Chat supports quoted replies, not separate discussion threads.

⁵ Delta Chat sends read acknowledgements through the official engine; displaying
per-recipient delivery/read receipts is not implemented in this integration.

### Delta Chat — reuse an existing profile

Delta Chat support uses the official Rust engine through the Go RPC client,
both pinned to **2.56.0**. The engine runs as a local subprocess over
stdin/stdout; no local HTTP server or Rust toolchain is required.

1. In the official Delta Chat app, export your **profile backup** from
   **Settings → Chats → Export backup** (wording varies by platform).
2. Keep the backup password shown during export.
3. In Loom's account settings, add **Delta Chat**, enter the backup's absolute
   local file path and its password, then save.

Loom imports the encryption keys, contacts, existing direct/group conversations
(including archived chats), and messages present in the backup. It does **not**
create a new account. The official client and Loom then share **the same profile
and conversations**; they are not isolated identities. The backup password and
path are not saved in Loom's provider configuration, and the source backup is
not modified. Email credentials alone cannot restore the keys or old history.

This first version supports receiving messages, sending text/files, quoted
replies, and editing or requesting deletion for everyone of your own encrypted
messages in existing conversations. Remote clients must process the deletion
request; it cannot erase screenshots or external copies. Account creation,
device-link QR pairing, contact/group creation, reactions and webxdc are not yet
supported. Sending to unencrypted conversations is refused.
Messages absent from both the backup and the relay cannot be recovered.

**Privacy:** decrypted messages are stored in Loom's local SQLite database.
Transport encryption does not protect those local copies, attachments, external
backups or optional AI processing. Disappearing messages are not a guarantee of
secure local erasure.

See the [Delta Chat setup, storage and limitations guide](docs/deltachat.md).

### Pinned messages

Loom provides a provider-neutral pinned-message panel for compatible
conversations. Pin and unpin actions are available from each message's action
bar, while the pin icon in the conversation header opens the complete list.
Each entry includes an explicit link back to the original message and requires
confirmation before it can be unpinned.

- **Slack:** pins are shared with everyone in the channel or conversation and
  stay synchronized with pins created or removed from other Slack clients.
- **WhatsApp:** Loom maps message pins to WhatsApp's personal starred messages.
  They are only visible to the current user; the success notification and pin
  panel identify them as personal.
- **Google Chat:** shared pins are implemented through the Developer Preview
  API described above.
- **Microsoft Teams:** pins are shared with everyone in the chat and stay
  synchronized with changes made from other Teams clients. Loom reads and
  updates the chat's `pinnedItems` thread property through the same private
  Teams web protocol as the rest of the integration. This does not require
  Microsoft Graph permissions or administrator consent for a Loom app.
- **Google Messages:** message pins are not currently supported.

Pinned messages are stored independently from the currently loaded timeline.
When a pin points to a message outside the local history window, Loom resolves
the message directly through the provider and opens a bounded historical
context around it. Returning to recent messages—or switching conversations—
leaves this historical context.

### Group and channel management

Group operations use a provider-neutral capability model: the frontend only
shows actions supported by the service that owns the conversation.

| Operation | WhatsApp | Slack | Teams | Google Chat |
|---|:---:|:---:|:---:|:---:|
| Create a group / space / channel | ✓ | ✓ | ✓ | ✓ |
| Rename | ✓ | ✓ | ✓ | ✓ |
| Edit description | ✓ | ✓ | ✓ | — |
| Change group photo | ✓ | — | — | — |
| Add members | ✓ | ✓ | ✓ | ✓ |
| Remove members | ✓ | ✓ | ✓ | ✓ |
| Promote / demote administrators | ✓ | — | ✓ | ✓ |
| Leave | ✓ | ✓ | ✓ | ✓ |

The conversation details panel displays remote group metadata and participants,
and lets authorized users perform the available operations. Changes made from
another client are reflected through real-time WhatsApp group events and
periodic remote refreshes for all compatible providers.

After a group rename is confirmed by the provider, Loom immediately updates the
conversation name in both the message header and the conversation list. The new
name is also persisted in the local conversation, linked account, and unified
contact records so subsequent refreshes and application restarts keep the
updated value. This update path is provider-neutral and applies to every
provider that advertises the rename capability.

Loom also exposes a generic `canSendMessages` state. Read-only conversations
show their history without a composer. This currently covers archived Slack
channels, Google Chat memberships that are not in the `JOINED` state, Teams
group chats the current user has left, and WhatsApp announcement groups where
the current user isn't an administrator.

When the last member leaves a Slack channel, Slack requires the channel to be
archived instead; Loom performs that fallback automatically.

> **Note:** The Teams integration uses the same private web services as the Teams client through a maintained fork of `mautrix-teams`. These are not public Microsoft Graph APIs and may change without notice.

---

## Tech stack

- **Backend:** Go + [Wails v2](https://wails.io/) (no Electron, no Node.js runtime)
- **Frontend:** React + TypeScript + Vite + TailwindCSS + [shadcn/ui](https://ui.shadcn.com/)
- **State management:** Zustand
- **Database:** SQLite (local, on-device)
- **i18n:** react-i18next

### Protocol libraries

The protocol layer relies on these libraries, including the excellent
[mau.fi](https://mau.fi/) ecosystem:

- [whatsmeow](https://github.com/tulir/whatsmeow) — WhatsApp
- [slack-go](https://github.com/slack-go/slack) — Slack
- [mautrix-gmessages](https://github.com/mautrix/gmessages) — Google Messages
- [mautrix-teams](https://github.com/yawks/mautrix-teams) — Microsoft Teams
- [Chatmail Go RPC client](https://github.com/chatmail/rpc-client-go) +
  [official Chatmail core](https://github.com/chatmail/core) — Delta Chat

Google Chat connects through the official Google Chat REST API.

### UI inspiration

The layout draws heavily from [Element Web](https://github.com/element-hq/element-web), the reference Matrix client, whose three-panel design (sidebar / conversation list / message view) sets the standard for multi-account messaging interfaces.

---

## Development

### Prerequisites

- [Go 1.26.6](https://golang.org/dl/) for Wails development (the module requires Go 1.26.2 or newer)
- [Node.js LTS](https://nodejs.org/)
- [Wails CLI v2](https://wails.io/docs/gettingstarted/installation)

```bash
GOTOOLCHAIN=go1.26.6 go install github.com/wailsapp/wails/v2/cmd/wails@v2.13.0
```

### Run in dev mode

```bash
cd frontend && npm install
cd ..
GOEXPERIMENT=jsonv2 GOTOOLCHAIN=go1.26.6 wails dev
```

Wails v2.13.0's CLI package loader cannot read Go 1.27's type export format.
If startup reports `internal error: package "html" without types`, use the
Go 1.26.6 command above; changing the application's imports will not fix it.

Current mautrix dependencies import `encoding/json/v2` and
`encoding/json/jsontext`. Go 1.26 requires `GOEXPERIMENT=jsonv2` for these
packages, including during Wails binding generation. Both `./start_dev.sh`
and `./build_dmg.sh` enable it automatically. For Go tests, use:

```bash
GOEXPERIMENT=jsonv2 GOTOOLCHAIN=go1.26.6 go test ./...
```

### Delta Chat engine (optional)

To use Delta Chat during development, install its pinned engine:

```bash
python3 scripts/install-deltachat.py
```

The installer requires Python 3, downloads the official release, verifies its
pinned SHA-256, and installs it under Loom's user configuration directory
(`Loom/tools`). Alternatively, specify an executable path in the provider form.
Loom does not download the engine automatically at startup.

### Mock mode

Launch Loom with a fully isolated, deterministic set of fake accounts,
conversations and messages:

```bash
GOEXPERIMENT=jsonv2 GOTOOLCHAIN=go1.26.6 wails dev -appargs "--mock"
```

For a built application, pass the flag directly:

```bash
./Loom --mock
```

Mock mode uses an in-memory database and never loads real accounts or messages.
The General settings remain usable and Accounts displays fake Slack and WhatsApp
accounts.

### Build for production

```bash
cd frontend && npm install && npm run build
cd ..
GOEXPERIMENT=jsonv2 GOTOOLCHAIN=go1.26.6 wails build
# output: build/bin/
```

For a macOS DMG with the Delta Chat engine bundled:

```bash
./build_dmg.sh
```

The script requires Python 3 to download and verify the engine. Local builds use
ad-hoc signing; set `LOOM_CODESIGN_IDENTITY` for a specific signing identity.
Plain `wails build` does not bundle the engine: install it separately or package
it alongside the application as described in the [Delta Chat guide](docs/deltachat.md#packaging).
The bundled components retain their [MPL-2.0 notices and source links](docs/deltachat-thirdparty.txt).

### Measuring idle/background CPU (macOS)

After building, run:

```bash
python3 scripts/profile_idle.py --restart --output /path/to/private/measurements
```

The opt-in diagnostic build waits two minutes and 30 seconds without active
synchronization, then records two minutes of Go CPU, OS process CPU and aggregate
Go/interface call counts, durations and string volumes. It leaves the built app
running and does not replace `/Applications/Loom.app`. An idle-sleep assertion is
held only for the measurement process; the display can still sleep.

`--max-wait 60` explicitly permits capturing background synchronization if strict
idle cannot be reached. Such a capture is **not** an idle baseline. Check
`quality.json`: sleep/wake or delayed captures are marked non-comparable. Compare
the same window state, duration and provider activity before/after; do not infer
total CPU savings from individual query or serialization benchmarks.

Profiling is otherwise disabled. `LOOM_CPU_PROFILE` names a new local output
file; `LOOM_CPU_PROFILE_DELAY`, `LOOM_CPU_PROFILE_DURATION` and optional
`LOOM_CPU_PROFILE_MAX_WAIT` accept Go durations. `LOOM_BRIDGE_DIAGNOSTICS=1`
enables aggregate bridge metrics during that capture. These metrics do not log
message contents or arguments, but the separate provider/application log may
contain personal data: do not share it without redaction.

For a repeatable contact-payload benchmark using a read-only database:

```bash
LOOM_BENCHMARK_DATABASE=/path/to/loom.db go test . -run '^$' -bench BenchmarkContactBridge -benchtime=20x
```

The `incremental-unchanged` case includes fingerprint computation and measures
the revision-only contact response. It reduces bridge traffic, but need not
reduce Go preparation time; measure the interface/whole process separately.
For a synthetic 10,000-message comparison of Slack's local snapshot rebuild
versus an unchanged warm-cache tick (no network or polling cadence changes):

```bash
go test ./pkg/providers/slack -run '^$' -bench BenchmarkPollingSnapshot -benchtime=100x
```
