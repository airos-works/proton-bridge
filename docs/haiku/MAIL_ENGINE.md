# The mail engine helper

`cmd/mail-engine` is the Bridge engine for a mail client that brings its own
window: air/OS Mail runs it as `lib/mail/ProtonEngine`, so a Proton account is
set up by signing in inside Mail, without the Bridge application. It is the
same engine as the application's (`internal/bridge`): Proton's API with its
pinned certificates, the encrypted vault, Gluon's IMAP server and the SMTP
server. What differs is who drives it.

- No window, tray icon, launcher, autostart or updater. The client's package
  carries the helper and updates it.
- No key store access. The client holds the vault key and passes it in the
  first request, so only one program asks the person for key store permission.
- Its own directories, given on the command line, so it never shares a vault or
  mail cache with an installed Bridge application. A lock file keeps two helpers
  out of the same directories.
- IMAP and SMTP listen on free loopback ports chosen at every start, with
  STARTTLS. The client learns the ports, the certificate and each user's local
  password from the helper and stores none of them.
- All Mail is not served over IMAP (every message is in a folder already), and
  usage reports stay off: those describe the Bridge application.

```
mail-engine --settings DIRECTORY --cache DIRECTORY [--log-level LEVEL]
```

`--settings` holds the vault, Gluon's database and the logs (`data/logs`);
`--cache` holds what can be downloaded again. The helper stops when its
standard input ends, so it cannot outlive the client.

## Protocol

One JSON object per line: requests on standard input, events on standard
output. Nothing else is written to standard output.

Requests (`op`):

| `op` | Fields | Meaning |
| --- | --- | --- |
| `start` | `vaultKey` | First request. Base64 of at least 32 random bytes; the same key at every start. |
| `login` | `username`, `password`, `verified` | Begin a sign-in. `verified` says the human verification the previous attempt asked for was completed. |
| `2fa` | `code` | The authenticator code a `login` event asked for. |
| `mailbox-password` | `password` | The second password of a two-password account. |
| `abort` | | Drop a sign-in that waits for input. |
| `logout` | `user` | Sign a user out; its mail cache is kept. |
| `remove` | `user` | Sign a user out and delete its data. |
| `state` | | Ask for a `state` event. |
| `quit` | | Stop. |

Events (`event`):

- `state`: `ready` (the servers listen and the saved users were loaded),
  `online`, `imapPort`, `smtpPort`, `certificate` (PEM), `version`, and `users`,
  each with `id`, `username`, `addresses` (the first is the primary), `state`
  (`connected`, `locked` while it loads or the network is away, `signed-out`),
  `password` (for the local servers, while connected), `synced` (the first full
  download finished), `syncing` and `progress`. Sent when the helper becomes
  ready and whenever any of it changes.
- `login`: `step` is `2fa`, `mailbox-password`, `human-verification` (with the
  `url` to open in a browser; then `login` again with `verified`), `done` (with
  the `user`) or `error`. `code` names a failure (`bad-credentials`, `bad-code`,
  `bad-mailbox-password`, `paid-plan`, `security-key`, `network`,
  `update-required`, …) and `message` is text for the person. A wrong code or
  mailbox password repeats its step with a `code`, and the sign-in stays alive.
- `sync`: `user`, `state` (`started`, `progress`, `finished`, `failed`),
  `progress` from 0 to 1 and `remaining` seconds, for the first download.
- `error`: `code`, `message`, optionally `user`. With `fatal` the helper stops.

A bad event of the Proton event stream, which the application asks the person
about, is always answered with a new synchronization. Security-key sign-in is
reported as unsupported (`security-key`), as in the rest of this port.

## Build and test

`tools/haiku/build-mail-engine.sh` builds `build-haiku/mail-engine` alone
(source `tools/haiku/env.sh` first, as for `build-engine.sh`).

`go test ./internal/mailengine` runs the protocol against a scripted Bridge
(every sign-in step and failure) and the real Bridge against go-proton-api's
local server (sign-in, IMAP with the reported certificate and password, a
second run that finds the user connected again). Two more tests run a client's
own programs with this test binary as their engine and are skipped without
them: `MAIL_PROTON_CLIENT` (Mail's `mail_proton_tests`: IMAP, SMTP and store
code) and `MAIL_PROTON_UI_CLIENT` (Mail's `mail_native_proton`: its windows, on
air/OS). None of them contacts Proton.
