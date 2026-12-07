# Delta Chat: existing profiles

Loom uses `github.com/chatmail/rpc-client-go/v2` and the official
`deltachat-rpc-server`, both pinned to **2.56.0**. Communication is local over
stdin/stdout, not an HTTP listener. Do not mix engine/client versions.

## Development setup

```sh
python3 scripts/install-deltachat.py
```

The script downloads the official release, verifies its pinned SHA-256, and
installs it in Loom's user configuration directory (`Loom/tools`). No Rust
toolchain is needed. Alternatively provide an explicit executable path in the
provider configuration. Nothing is downloaded automatically at application start.

## Reuse a profile (do not create a new account)

1. In the official Delta Chat application, export a **profile backup** from
   Settings → Chats → Export backup (wording depends on the platform/version).
2. Keep the backup password shown by Delta Chat.
3. Add a **Delta Chat** provider in Loom. Enter the absolute backup file path and
   backup password. Saving imports the backup locally; connecting starts network
   activity.
4. Loom restores the encryption keys, contacts, groups and the messages present
   in that backup. Initial import is not limited by Loom's usual history lookback.
5. After a successful import, the source backup is no longer needed by Loom.
   Neither its path nor its password is saved in provider configuration.

The official client and Loom now represent **the same profile**, not isolated
identities. The official engine handles multi-device transport behavior.
Use a fresh backup and do not point Loom at the official client's live database.
Messages deleted before the backup, or no longer on the relay, cannot be recovered.
If a backup comes from a newer incompatible engine, import fails explicitly;
update the pinned client and engine together rather than bypassing version checks.

## First-version scope

- Imported direct and group conversations, including archived conversations.
- Existing local history, incoming messages, text/file sending and quoted replies.
- Read acknowledgements sent through the official engine.
- Editing your own encrypted messages and requesting deletion for all chat
  members through the official engine. Local message state updates only after
  the engine accepts the operation; remote clients must process the request.
  Incoming, system and unencrypted messages cannot be modified by these actions.
- Sending to unencrypted conversations is refused.
- No new-account creation, device-link QR flow, contact/group creation,
  reactions or webxdc integration yet.
- Messages removed by the engine (including expired messages) are cleared from
  Loom's canonical message rows during reconciliation. This is not secure disk
  erasure: SQLite journals, quoted copies, external backups and attachments can
  retain data. Do not assume disappearing messages erase every local copy.
- Loom does not install an always-running background service. It receives while
  running and catches up on reopening, within the relay's retention limits.

## Privacy and storage

The imported profile lives under the user configuration directory at
`Loom/deltachat-N/chatmail`, with a private top-level directory. The source backup
is never modified. The backup password is erased from the input configuration
before the provider manager persists it. Raw engine diagnostics are not logged.
Removing the provider deletes Loom's imported profile copy, not the source
backup or the official client's profile.

As with other Loom providers, decrypted messages enter Loom's SQLite database.
The engine's encryption in transit does **not** make Loom's local database,
attachments, search, backups or optional AI features end-to-end encrypted.
Protect the operating-system account and enable disk encryption.

## Packaging

`build_dmg.sh` includes the pinned engine in the macOS application resources.
Other packagers should place it next to Loom's executable, or install it in
`Loom/tools`. On Windows use the name `deltachat-rpc-server.exe`.
Sign embedded binaries as part of the final application signing step.
For a signed DMG build, set `LOOM_CODESIGN_IDENTITY` to the signing identity;
local builds default to ad-hoc signing. The bundle includes a third-party notice
with the MPL-2.0 license and corresponding source links.

## Tests

```sh
go test -race ./pkg/providers/deltachat
LOOM_DELTACHAT_ENGINE=/absolute/path/to/deltachat-rpc-server \
  go test ./pkg/providers/deltachat -run TestEngineSmoke
```

The engine smoke test uses a temporary local profile directory and performs no
network connection or real account creation.
