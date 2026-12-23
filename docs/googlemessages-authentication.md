# Google Messages authentication

Loom uses `mautrix-gmessages/pkg/libgm`, not the complete Matrix connector.
Google account cookies and phone-pairing keys are stored in the provider's
private `googlemessages-session.json` file. Treat this file as a credential.

## Browser-bound sessions

The [upstream authentication instructions](https://docs.mau.fi/bridges/go/gmessages/authentication.html)
require a private login session **without Device Bound Session Credentials
(DBSC)**. A cookie bound to Chrome cannot be renewed by libgm, which does not
possess Chrome's device-bound session key. Login can initially work and later
fail with a polling HTTP 401.

Loom disables Chromium's `DeviceBoundSessions`,
`DeviceBoundSessionsForRestrictedSites`, and `EnableBoundSessionCredentials`
features in its disposable authentication browser profile. This does not change
the user's normal browser profile, system settings, or managed browser policies.
BotGuard remains enabled and is handled through the upstream extraction script
when Google requests attestation.

Already-issued browser-bound credentials cannot be repaired by changing the
launch flags. After installing this fix, authenticate again through Loom's
browser window. Do not copy cookies from a normal Chrome session with DBSC
enabled. An administrator-enforced session policy may still prevent a compatible
login.

## Diagnosing expiry versus wake failures

Session diagnostics are written to `Loom/logs/googlemessages-<instance>.log`
under the user configuration directory. Entries contain process ID, stage,
credential-presence booleans, cookie count, and fixed error labels, never cookie
values, authentication tokens, account emails, or message bodies.

Compare `pairing_completed`, `polling_opened`, `listener_failed`, and
`invalidating_credentials` timestamps. A failure during sleep can be displayed
only after wake; that does not mean wake caused the failure.

The provider attempts one fresh reconnection for a polling HTTP 401 before
invalidating credentials. A confirmed Google login failure clears cookies but
retains the phone pairing. A revoked pairing clears pairing keys while retaining
Google cookies. Neither path should silently resurrect rejected credentials.

Upstream also tracks a similar two-hour expiry report:
https://github.com/mautrix/gmessages/issues/204
