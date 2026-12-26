# Journaling with Postfix

An IMAP account is a **snapshot**: a sync archives what is in the mailbox at
that moment. A message that arrives and is deleted between two syncs never
reaches the archive, and whoever controls the mailbox decides what the
archive sees.

An **smtp account** is **complete**: your own mail server sends the archive a
copy of every message as it passes through, over SMTP. This is how
[piler](https://www.mailpiler.org) works, and it needs control over the mail
server. Hosted mailboxes (GMX, mail.de, Gmail) cannot do it; Microsoft 365
can, with its journal rules (see [Exchange Online](#exchange-online)), and so
can Exchange Server on premises (see
[Exchange Server (on premises)](#exchange-server-on-premises)).

Journaling has two sides. The operator turns the archive's SMTP server on,
creates the smtp account and the secret your mail server logs in with
([Set up the archive](#set-up-the-archive)); you, or whoever runs your mail
server, configure Postfix ([Set up Postfix](#set-up-postfix)). Agree the
archive's SMTP address and port with your operator first.

```text
 internet ──► Postfix ──► mailboxes (IMAP)
                │
                └── copy of every message ──► archivum :2525 ──► smtp account
```

The archive stores each copy with its **envelope**: the sender, the
recipients the server delivered to (BCC recipients included), the time, the
client address and its HELO name. The message view shows it, and the `to:`
filter finds envelope recipients, so a search for a BCC recipient finds the
message. Only the owner of the smtp account sees its envelopes. Users with
[access by address](./users.md#access-by-address) see the messages of their
addresses, never the envelope.

![A message received over SMTP: the envelope lists counsel@lawfirm.example, a BCC recipient the headers do not show](../public/screenshots/envelope.png)

The accounts page marks each account *snapshot (IMAP)* or *complete (SMTP)*,
and shows for an smtp account its addresses and when it last received a
message.

## Set up the archive

1. **The operator** turns the SMTP server on in the instance's `.env` and
   restarts the web server. By default mail servers log in over TLS
   (`ARCHIVUM_SMTP_AUTH=required`), which a hosted instance needs: its
   customers' mail servers connect over the internet. That needs a
   certificate for the name they connect to (see
   [The hosted SMTP port](./operations.md#the-hosted-smtp-port) and
   [SMTP certificate](./operations.md#smtp-certificate)):

   ```sh
   ARCHIVUM_SMTP_LISTEN=:2525
   ARCHIVUM_SMTP_HOSTNAME=archive.customer.example
   ARCHIVUM_SMTP_TLS_CERT=/tls/fullchain.pem
   ARCHIVUM_SMTP_TLS_KEY=/tls/privkey.pem
   ARCHIVUM_SMTP_MAX_SIZE=50M
   SMTP_BIND=0.0.0.0
   SMTP_PORT=587
   COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml
   ```

   For a Postfix on the archive's own host or a network the operator
   controls, the allowlist can be the only gate instead, without a login
   (`off`):

   ```sh
   ARCHIVUM_SMTP_LISTEN=:2525
   ARCHIVUM_SMTP_AUTH=off
   ARCHIVUM_SMTP_ALLOWED_NETWORKS=172.16.0.0/12
   ARCHIVUM_SMTP_MAX_SIZE=50M
   ```

   ```sh
   docker compose up -d web
   ```

   The log shows `smtp on` with the address, the mode (`auth`), the allowed
   networks and the size limit. Compose publishes the port on
   `127.0.0.1:2525` unless `SMTP_BIND` and `SMTP_PORT` say otherwise. See
   [Configuration](../reference/configuration.md#smtp).

2. **The operator**, as an admin, creates the account and the address it
   receives for. In the web UI: **Accounts → Add account → SMTP
   journaling**, with a name and the address. On the command line:

   ```sh
   ./archivum account add-smtp journal --address archive@archive.local
   ```

   The web UI then shows the Postfix lines below, filled in with the
   address (with logins, those of
   [Log in with an SMTP secret](#log-in-with-an-smtp-secret), with the
   account's user name); the account's page repeats them under **Mail server setup**
   (also in its row menu on the Accounts page). It only routes a domain that
   looks like the archive's alone (`archive.local`, or a name ending in
   `.local`, `.internal`, `.test` or `.invalid`). For an address like
   `journal@example.com` it warns and uses `archive@archive.local`, because a
   transport for `example.com` would send all of that domain's mail to the
   archive. **Edit** under *Connection* on the account's page changes the
   addresses (admins only).

   The address is only a name for the archive: `archive.local` needs no DNS
   and no MX record, because Postfix delivers to it with a transport (below).
   An address carries no `+`; the part after `+` is reserved for the original
   recipient. More addresses: **Edit** under *Connection*, or
   `account smtp-addresses journal --add ADDRESS`.

3. **The operator** creates the secret the mail server logs in with (not
   needed with `off`). In the web UI, on the account's page under
   **SMTP secrets**: **New secret**, with your password (and a code with
   2FA). The dialog shows the user name, the secret and the password map
   line once, each with a copy button; the account's **Mail server setup**
   then has the login lines with the user name filled in. On the command
   line:

   ```sh
   ./archivum account smtp-secret journal --new
   ```

   It prints the user name (`smtp-` and the account's ID, for example
   `smtp-42`), the secret, once, and the line for Postfix's password map
   ([Log in with an SMTP secret](#log-in-with-an-smtp-secret)). Hand them to
   whoever runs the mail server over a safe channel. See
   [SMTP secrets](../reference/cli.md#smtp-secrets) for new secrets and
   revoking, and [The account's page](./accounts.md#the-account-s-page) for the
   web UI. Any admin can revoke any account's secrets on the Users page,
   for example after locking the owner
   ([Managing users](./users.md#managing-users)).

### Who may connect

With `ARCHIVUM_SMTP_AUTH=required` (the default), a mail server may
connect from any address. It has to switch to TLS with `STARTTLS` and log in
with the user name and a secret of one smtp account, and it hands over mail
only for that account's addresses. If the operator also sets
`ARCHIVUM_SMTP_ALLOWED_NETWORKS`, a mail server must be in it as well.

With `ARCHIVUM_SMTP_AUTH=off`, the archive accepts connections only from
`ARCHIVUM_SMTP_ALLOWED_NETWORKS` and answers everyone else with `554`.
Your mail server connects from its own address: tell the operator exactly
that one, and tell them when it changes.

For the operator: a Postfix **on the archive's host** reaches the published
port from the gateway of the Compose network, an address like `172.18.0.1`,
not from `127.0.0.1` or its own address. Find it with:

```sh
docker network inspect "$(basename "$PWD")_default" --format '{{(index .IPAM.Config 0).Gateway}}'
```

and allow it, or allow `172.16.0.0/12`, Docker's default range. A Postfix on
another machine connects from its own address; allow exactly that one
(`SMTP_BIND` publishes the port for it).

STARTTLS is on when `ARCHIVUM_SMTP_TLS_CERT` and `ARCHIVUM_SMTP_TLS_KEY`
name a certificate and key. With `off` there is no SMTP login: keep the port
off the internet. The allowlist is the only gate.

## Set up Postfix

This part is yours, on your mail server. Postfix delivers the copies over a
transport, so the archive's domain needs no DNS. `[127.0.0.1]:2525` is the
address when Postfix runs on the archive's host with `off`; for a hosted
archive, which needs a login, use the transport in
[Log in with an SMTP secret](#log-in-with-an-smtp-secret) instead:

```text
# /etc/postfix/transport
archive.local   smtp:[127.0.0.1]:2525
```

```sh
postmap /etc/postfix/transport
postconf -e 'transport_maps = hash:/etc/postfix/transport'
```

Then pick one of two ways to copy every message.

### Variant A: always_bcc

```sh
postconf -e 'always_bcc = archive@archive.local'
postfix reload
```

Simple, but the copy carries only `archive@archive.local` as its envelope
recipient: the archive does not learn who the message was delivered to, so
**BCC recipients are lost**. The `To` and `Cc` headers are in the message as
always.

### Variant B: recipient_bcc_maps (recommended)

Postfix looks up `recipient_bcc_maps` for every envelope recipient of every
message it accepts, incoming and outgoing. A regular expression encodes the
recipient in the copy's address, and the archive decodes it again:
`archive+alice=example.com@archive.local` is stored as the recipient
`alice@example.com`.

```text
# /etc/postfix/archive_bcc (regexp)
if !/@archive\.local$/
/^(.+)@(.+)$/   archive+${1}=${2}@archive.local
endif
```

```sh
postconf -e 'recipient_bcc_maps = regexp:/etc/postfix/archive_bcc'
postfix reload
```

Postfix sends one copy with one recipient per original recipient. Sent mail
is covered too: its recipients are envelope recipients when it enters
Postfix.

- **No `sender_bcc_maps`** with the same expression: it would add a second
  copy whose address encodes the *sender*, and the archive would store the
  sender as a recipient.
- The `if !/@archive\.local$/` line keeps Postfix from copying the copies.
- With a content filter (Amavis as `content_filter`), address mappings must
  run on one side of the filter only. Postfix's FILTER_README sets
  `receive_override_options = no_address_mappings` in `main.cf`, before the
  filter, and leaves it off on the reinjection port. Otherwise the map runs
  twice and the archive gets two copies with different bytes, stored as two
  messages.

A copy for many recipients may arrive in several transactions: Postfix sends
at most `smtp_destination_recipient_limit` (50) recipients at a time, and
retries only the recipients that failed. The archive merges them into one
stored message with all recipients.

### Log in with an SMTP secret

With `ARCHIVUM_SMTP_AUTH=required` (the default), Postfix logs in with
the user name and the secret from your operator. It needs the SASL modules
for `PLAIN` and `LOGIN` (Debian and Ubuntu: `apt install libsasl2-modules`).
A transport of its own keeps the login and the strict TLS to the archive:

```text
# /etc/postfix/master.cf
archive   unix  -  -  n  -  2  smtp
  -o smtp_sasl_auth_enable=yes
  -o smtp_sasl_password_maps=hash:/etc/postfix/archive_sasl
  -o smtp_sasl_security_options=noanonymous
  -o smtp_sasl_tls_security_options=noanonymous
  -o smtp_tls_security_level=secure
```

```text
# /etc/postfix/transport
archive.local   archive:[archive.customer.example]:587
```

```text
# /etc/postfix/archive_sasl
[archive.customer.example]:587   smtp-42:mas_…
```

```sh
chmod 0600 /etc/postfix/archive_sasl
postmap /etc/postfix/archive_sasl /etc/postfix/transport
postfix reload
```

- `archive.customer.example` is the name your operator gave you, the one in
  the archive's certificate; `smtp-42` and the secret are the ones printed
  for your smtp account.
- `smtp_tls_security_level=secure` verifies the certificate and the host
  name, so nobody in between can strip `STARTTLS` and read the secret.
- Leave `smtp_sasl_auth_soft_bounce` at its default (`yes`): a refused login
  (an old or mistyped secret) then keeps the copies in the queue instead of
  dropping them.
- **A new secret:** the operator creates it with a grace period (7 days by
  default) in which the old one still works. Put the new one into
  `archive_sasl`, run `postmap /etc/postfix/archive_sasl` and
  `postfix reload` before the grace period ends.

**Several smtp accounts on one mail server.** A login hands over mail only
for its own account; an address of another account gets `451` and stays in
the queue. Give each smtp account an address in a domain of its own
(`archive@sales.archive.local`, `archive@legal.archive.local`), and each its
own transport and password map:

```text
# /etc/postfix/master.cf
archive_sales   unix  -  -  n  -  2  smtp
  -o smtp_sasl_auth_enable=yes
  -o smtp_sasl_password_maps=hash:/etc/postfix/archive_sasl_sales
  -o smtp_sasl_security_options=noanonymous
  -o smtp_sasl_tls_security_options=noanonymous
  -o smtp_tls_security_level=secure
archive_legal   unix  -  -  n  -  2  smtp
  -o smtp_sasl_auth_enable=yes
  -o smtp_sasl_password_maps=hash:/etc/postfix/archive_sasl_legal
  -o smtp_sasl_security_options=noanonymous
  -o smtp_sasl_tls_security_options=noanonymous
  -o smtp_tls_security_level=secure
```

```text
# /etc/postfix/transport
sales.archive.local   archive_sales:[archive.customer.example]:587
legal.archive.local   archive_legal:[archive.customer.example]:587

# /etc/postfix/archive_sasl_sales
[archive.customer.example]:587   smtp-42:mas_…
# /etc/postfix/archive_sasl_legal
[archive.customer.example]:587   smtp-43:mas_…
```

Each transport opens at most 2 connections. The archive takes at most 8 from
one address (`ARCHIVUM_SMTP_MAX_CONNS_PER_ADDR`): for more than 4 smtp
accounts, ask the operator to raise it.

## When a copy is refused

Postfix adds BCC copies with `NOTIFY=NONE`. If the archive answers a copy with
a **permanent error (`5xx`)**, Postfix drops it: no bounce, no notice, only a
line in the Postfix log. The archive therefore refuses permanently only what
cannot work. It logs every permanent refusal (`5xx`) at error level with
client address, sender, recipients and reason (never the content); a
temporary one (`4xx`), after which Postfix retries, is logged at warning
level, and an address of another smtp account than the login's at error
level:

| Answer | When | Result |
|---|---|---|
| `554` | The client is not in the allowlist. | Postfix drops the copy. |
| `550` | No smtp account receives for the address. | Postfix drops the copy. |
| `552` | The message is larger than `ARCHIVUM_SMTP_MAX_SIZE`. | Postfix drops the copy. Postfix usually checks the size the archive announces itself and drops the copy without connecting: then only the Postfix log has it (`exceeds size limit`). |
| `535` | The login failed: an unknown, revoked or expired secret, or a user name that does not belong to the secret. | Postfix keeps the copy queued and retries (`smtp_sasl_auth_soft_bounce`, on by default). |
| `454` | 20 failed logins from the mail server's address within 15 minutes: no login from it for 15 minutes. Also when the archive could not check a login. | Postfix keeps the copy queued and retries. |
| `451` | With a login required: no `STARTTLS` (`4.7.0`), no login, or a secret revoked or expired since the login (`4.7.0`), or an address of another smtp account than the login's (`4.7.1`). Always: the account is disabled (`4.2.1`), or storing failed. | Postfix keeps the copy queued and retries. |
| `452` | The recipient's customer group or the instance reached its [storage limit](#storage-limits) (`4.3.1`). With a login required also after 100 recipients refused with `550` on the connection (`4.5.3`). | Postfix keeps the copy queued and retries. |
| `421` | More than 16 connections at once, or with a login required more than 8 from one address, or a new message after 100 recipients refused with `550` on the connection. | Postfix retries later. |

With a login required, a connection that has not logged in within 60
seconds, or earlier when all connections are in use, is closed without an
answer; Postfix retries later as well.

So:

- `ARCHIVUM_SMTP_MAX_SIZE` must be at least Postfix's
  `message_size_limit` (`postconf message_size_limit`; 10 MB by default).
- Disabling an smtp account keeps its copies in the Postfix queue for
  `maximal_queue_lifetime`, 5 days by default. Then Postfix drops them:
  **disabling an account for longer loses mail.**
- A message is acknowledged only after it is stored for every account it is
  addressed to. An acknowledged message is in the archive.

Postfix opens up to `smtp_destination_concurrency_limit` (20) connections to
one destination; the archive takes 16, with a login required at most 8 from
one address, and answers more with `421`. Set a lower limit for the
archive's transport to keep the log clean (the transports in
[Log in with an SMTP secret](#log-in-with-an-smtp-secret) already have 2):

```text
# /etc/postfix/master.cf
archive   unix  -  -  n  -  10  smtp
```

and use `archive:[127.0.0.1]:2525` instead of `smtp:[127.0.0.1]:2525` in the
transport map.

### Storage limits

When the operator sets [storage quotas](./operations.md#storage-and-quotas),
the archive defers new journal mail of a customer group whose quota is
exceeded beyond the SMTP overflow share (`overflow`: 100 % plus
`ARCHIVUM_STORAGE_SMTP_OVERFLOW_PERCENT`, 10 % by default), of every
group when the instance's quota is, and of every group while the disk is
below its reserve (`disk_low`). From 100 % to the overflow, mail is still
accepted, with a warning in the archive's log, so that the operator has
that headroom to react to the `full` alert. A storage limit always gets
`452 4.3.1 insufficient system storage, try again later`, never a `5xx`:
Postfix keeps the copy queued and retries.

- **Per recipient.** The answer comes at `RCPT`, for that recipient only.
  With `ARCHIVUM_SMTP_AUTH=required` (the default) a transaction holds
  the login's smtp account only, so the `452` defers the whole message.
  With `off`, a recipient of another group in the same transaction is
  accepted and stored, and Postfix retries only the deferred one.
- **At `DATA`.** The limit is checked again before the message is written.
  The archive answers only after the whole body, as SMTP requires: if every
  account of the transaction is now deferred, the body is dropped unread
  and nothing is written; with `off` and several groups, the copies of the
  groups below the limit are stored and the answer is `452`. Postfix then
  retries the message; the retry merges into what was stored, nothing is
  stored twice.
- **Queue lifetime.** Postfix drops a copy that is still deferred after
  `maximal_queue_lifetime` (5 days by default). Keep it at least that long
  for the archive's transport, watch the alerts and the queue (below), and
  raise the quota or free space before then: **a copy deferred for longer
  is lost.**
- **Logs.** The archive logs a deferral at warning level (`smtp recipient
  deferred` or `smtp message deferred`, with `code=452`, `reason=storage`,
  the account and group IDs and the state). Per group, the first deferral
  after a change of state is logged in full, then one summary line a minute
  with the count (`smtp storage deferred since the last line`), so that a
  full group's retries do not flood the log.

## Monitoring

The archive cannot tell a broken setup from a quiet mailbox, so watch your
mail server. Two checks cover both kinds of failure:

- **The queue.** Copies for the archive that wait in the queue mean `4xx`
  answers, an archive that is down, a disabled account or a reached
  [storage limit](#storage-limits):

  ```sh
  mailq | grep -c archive.local
  qshape deferred | head
  ```

- **The log.** A refused copy (`5xx`) never reaches the queue. It shows up
  once in the log, as `status=bounced` for the archive's address:

  ```sh
  grep 'to=<archive' /var/log/mail.log | grep 'status=bounced'
  ```

On the archive's side, the Accounts page shows for each smtp account when it
last received a message (the operator sees the same in `./archivum status`), and
the web server logs every refusal, in the log the operator reads: a copy
Postfix drops (`5xx`) at error level, one it keeps queued (`4xx`) at
warning level. Failed logins are logged as `smtp auth failed` (warning) with
the client address and a reason (`unknown`, `revoked`, `expired`,
`wrong_user`, ...), and a refused `MAIL` as `smtp mail refused` (warning).
After 3 refused logins or `MAIL` commands the archive closes the connection
(`smtp connection closed`); Postfix retries later.

## What an address covers

[Access by address](./users.md#access-by-address) opens the messages whose
envelope names the address as sender or as a recipient. What the envelope
names depends on how the copies reach the archive:

- **Variant B** (`recipient_bcc_maps`): the sender (MAIL FROM) and every
  recipient Postfix makes a copy for, incoming and outgoing. An address
  that only a later step expands, such as a local alias or a list manager
  after Postfix, is named as the address the message was sent to, not as
  its members.
- **Variant A** (`always_bcc`): only the sender. The recipients are not in
  the envelope, so an address opens only the mail it sent.
- **Exchange Online and Exchange Server:** the report's sender and its
  recipients, with the members of expanded groups and forwarding addresses.
- **Fills and imports of files** have no envelope: an address opens none of
  their messages, whatever their headers say.
- A copy delivered again with the same content keeps the time of its first
  delivery, so it counts for the period it first arrived in.

To check, send a test message and look at its envelope in the message view
(as the account's owner): the addresses listed there are the ones an entry
can open it by.

## Exchange Online

Microsoft 365 runs no Postfix you control and cannot log in to the
archive, but its **journal rules** send a *journal report* of every message
to an outside address: a message of its own, with the original message
attached unaltered and the sender and every recipient, Bcc included,
listed in its body. The archive takes these reports at a **journal
address** of an smtp account, without a login, only from Microsoft's
sending ranges and only over TLS. It stores the attached original, byte
for byte, with the report's sender and recipients as its envelope, as if
Postfix had delivered it.

```text
 Exchange Online ──journal report──► archivum :25 ──► smtp account
   journal rule        (journal-…@archive.customer.example)
       │
       └── reports it could not deliver ──► alternate journaling mailbox
                                            └──► import --exchange-reports
```

A journal address is `journal-` and 52 random characters at the archive's
SMTP host name, for example
`journal-…@archive.customer.example`. The part before the `@` is the
secret: Exchange Online sends from addresses shared by every Microsoft 365
tenant, so the address, not the sending address, says which account a
report is for. Whoever knows it can hand over mail for the account, as with
an [SMTP secret](#log-in-with-an-smtp-secret).

### What the operator does

1. **Turn the path on.** It needs `ARCHIVUM_SMTP_AUTH=required` (the
   default) and port 25: Exchange Online's connectors deliver there and
   have no port setting. Add to the instance's `.env`, next to the settings
   of [Set up the archive](#set-up-the-archive):

   ```sh
   ARCHIVUM_SMTP_HOSTNAME=archive.customer.example
   ARCHIVUM_SMTP_MICROSOFT_NETWORKS=builtin
   ARCHIVUM_SMTP_MAX_SIZE=64M
   COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml:docker-compose.smtp25.yml
   ```

   ```sh
   docker compose up -d web
   ```

   `smtp on` in the log then shows `microsoft_networks` with the number of
   ranges. See
   [Exchange Online on port 25](./operations.md#exchange-online-on-port-25)
   for each setting. In short:

   - **The host name.** `ARCHIVUM_SMTP_HOSTNAME` must be set, to the
     name in the archive's certificate: it is the domain of every journal
     address, and Exchange Online's connector checks the certificate
     against it. Unset, the server logs `smtp hostname not set` at start,
     and the web UI and the command line show a new journal address without
     a host name, with a note to set the variable.
   - **Other Microsoft clouds.** `builtin` is Microsoft's Worldwide list,
     which includes GCC. For GCC High, DoD or 21Vianet give that cloud's own
     sending ranges instead, from its own page, comma-separated
     (`ARCHIVUM_SMTP_MICROSOFT_NETWORKS=23.103.191.0/24,…`).
   - **The allowlist.** With `ARCHIVUM_SMTP_ALLOWED_NETWORKS` set, it
     must contain those ranges too, or Exchange Online gets `554`; the
     server logs `smtp microsoft networks not covered by the allowlist` at
     start, with the ranges it misses.
   - **The message size.** Exchange Online encodes mail that leaves
     Microsoft, about a third larger, and the report adds its own part. Set
     `ARCHIVUM_SMTP_MAX_SIZE` to at least the tenant's largest
     message × 1.37 plus 1 MiB: `64M` for Microsoft's default of 36 MB,
     `210M` for the maximum of 150 MB. A larger report gets `552`.
   - **The connection cap.** Exchange Online delivers every tenant's
     reports from a few shared addresses, and the archive takes at most 8
     connections from one address (`ARCHIVUM_SMTP_MAX_CONNS_PER_ADDR`).
     More get `421`, which Exchange Online retries; with many Microsoft 365
     customers, raise the cap.

2. **Create the account and its journal address.** The smtp account comes
   first, as in [Set up the archive](#set-up-the-archive), step 2; Exchange
   Online does not use its address. Then, in the web UI, on the account's
   page under **Exchange Online journal addresses**: **New journal
   address**, with your password (and a code with 2FA). The dialog shows
   the address and the line of the journal rule once, each with a copy
   button; closing it removes them from the page. On the command line:

   ```sh
   ./archivum account smtp-secret journal --new --journal-address
   ```

   It prints the address once, with a hint when the path is not on yet.
   Hand the address to the tenant's admin over a safe channel. The dialog
   shows only the part before the `@` when the web server does not know the
   host name: the SMTP server is off, or `ARCHIVUM_SMTP_HOSTNAME` is
   not set.

![The section Exchange Online journal addresses of the smtp account journal: one active address, and the Exchange Online lines with the archive's host name](../public/screenshots/account-smtp-journal.png)

The section lists the account's journal addresses by their last four
characters (`journal-…q7rz`), with their state, when each was created,
until when it is valid and when it was last used, and **Revoke**. It says
when Exchange Online cannot deliver yet: the SMTP server is off, runs with
`ARCHIVUM_SMTP_AUTH=off` (mail to a journal address is then refused),
or `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` is not set. Below it are the
tenant's lines, with the archive's host name filled in. With
`ARCHIVUM_SMTP_HOSTNAME` unset it says so, and the tenant's lines
carry the placeholder `archive.customer.example` instead of the host name.

### What the tenant's admin does

In Exchange Online PowerShell (`Connect-ExchangeOnline`), with the
archive's host name and the journal address:

```powershell
# Exchange Online PowerShell (Connect-ExchangeOnline)
Set-TransportConfig -JournalingReportNdrTo "alternate-journal@customer.example"
New-OutboundConnector -Name "archivum" -ConnectorType Partner -RecipientDomains archive.customer.example -UseMXRecord $false -SmartHosts archive.customer.example -TlsSettings DomainValidation -TlsDomain archive.customer.example
New-JournalRule -Name "archivum" -JournalEmailAddress "journal-…@archive.customer.example" -Scope Global -Enabled $true
```

1. **The alternate journaling mailbox** (`-JournalingReportNdrTo`) takes
   every report Exchange Online could not deliver, as the attachment of a
   bounce: those the archive refused and those it deferred for longer than
   24 hours. It must be **outside Microsoft 365**, which refuses one of its
   own mailboxes there, and **outside the archive**, which may be what
   refused the reports. Someone must watch it: a report is lost only if
   this mailbox rejects it too.
2. **The connector** sends mail for the archive's host name to the
   archive, on port 25, only over TLS and only to a server whose
   certificate a trusted authority issued for that name
   (`DomainValidation`). So the journal address never crosses the internet
   in clear text, and nobody can pose as the archive.
3. **The journal rule** sends a report of every message (`-Scope Global`)
   to the journal address; put the address from the dialog in place of
   `journal-…@archive.customer.example`. `-Scope Internal` or `External`,
   or `-Recipient` for one mailbox or group, journal less.

### Answers and the 24-hour limit

| Answer | When | Result |
|---|---|---|
| `250` | The report is stored. | |
| `550` | An unknown, revoked or expired journal address, one of a removed account, or an address that starts with `journal-` but is not one (`5.1.1`). | The report goes to the alternate journaling mailbox at once. |
| `552` | The report is larger than `ARCHIVUM_SMTP_MAX_SIZE`. | The same. |
| `554` | The client is not in the allowlist. | Exchange Online cannot hand over anything until the allowlist covers its ranges. |
| `451` | No TLS, a client outside the ranges, or an address that does not start with `journal-` (`4.7.0`); journal addresses of two smtp accounts in one message (`4.7.1`); the account is disabled (`4.2.1`), or storing failed. | Exchange Online retries, for 24 hours. |
| `452` | The account's customer group or the instance reached its [storage limit](#storage-limits) (`4.3.1`), or 100 recipients were refused with `550` on the connection (`4.5.3`). | The same. |
| `421` | More than 16 connections at once, more than 8 from one address, or a new message after 100 recipients refused with `550` on the connection. | Exchange Online retries later. |

Exchange Online keeps a deferred report for **24 hours**, not Postfix's 5
days. After that, and after any `5xx`, it sends the report to the
alternate journaling mailbox. So a storage limit never drops a report, but
one deferred for more than a day waits in that mailbox: raise the quota or
free space within a day, and disable an smtp account that receives from
Exchange Online for less than a day. If a journal address stays refused,
Microsoft may contact the tenant and turn the journal rule off.

**Getting the reports back.** The tenant exports the alternate journaling
mailbox (`.eml` files, an mbox or a Maildir) and hands the export to the
operator, who imports it into the account:

```sh
./archivum import journal --exchange-reports --from /import/alternate-mailbox.mbox --format mbox --dry-run
./archivum import journal --exchange-reports --from /import/alternate-mailbox.mbox --format mbox
```

It stores each report exactly as a delivery would have: the original in
`JOURNAL`, with the envelope from the report, merged with what did arrive,
so running it twice adds nothing. It takes only the reports sent to a
journal address of that account, current or old (revoked and expired ones
count, since the archive keeps them until the account is purged), and
lists the others by their hints; the mailbox collects the failed reports
of the whole tenant. See
[Exchange Online reports from the alternate journaling mailbox](./importing.md#exchange-online-reports-from-the-alternate-journaling-mailbox).
Outlook's **Send Again** on such a bounce is no way back: it does not come
from Microsoft's journal path, and the archive answers it `451`.

### What is stored

- **The original, not the report.** The archive stores the message
  attached to the report, byte for byte. Its envelope comes from the
  report: the sender, and the `To`, `Cc`, `Bcc` and other recipients with
  the members of expanded groups and forwarding addresses, at most 10 000
  (`smtp journal report recipients left out` names how many more there
  were). The message view shows it like a Postfix envelope; the journal
  address is never part of it.
- **Usually one location.** Exchange Online can send several reports for
  one message, for example for many recipients or for internal and
  external ones. They merge into one location with all their recipients
  when each report carries the same bytes of the original, which Microsoft
  does not document; otherwise the message has one location per report,
  each with its own recipients. A retried and an imported report merge the
  same way.
- **Anything else** sent to a journal address, a message that is not a
  journal report the archive recognizes, is stored as it arrived, without
  envelope recipients (`smtp journal report not recognized, stored as
  received`); its headers then show the journal address to whoever can read
  the account.

### Monitoring Exchange Online

- **The tenant** watches the alternate journaling mailbox: anything in it
  is a report the archive did not get, to be exported and imported as
  above. The message trace in the Exchange admin center (**Mail flow →
  Message trace**), for the journal address, shows deferred and failed
  deliveries.
- **The archive** shows for each smtp account when it last received a
  message (Accounts page, `./archivum status`). The operator's log has
  `smtp journal address refused` with a reason (`malformed`, `unknown`,
  `revoked`, `expired`, `account_removed`), the client address and, where
  known, the address's ID and hint, never the address; per reason at most
  one line a minute, with the count of those not logged (`not_logged`).
  Refused journal addresses are not counted against the client address:
  Microsoft's addresses are shared by every tenant.

### Rotation

**New journal address** (or `--new --journal-address`) keeps the current
address valid for a grace period, 7 days by default, up to 30, or revokes
it at once. Change the journal rule within it:

```powershell
Set-JournalRule -Identity "archivum" -JournalEmailAddress "journal-…@archive.customer.example"
```

A rule, connector or contact created with the steps of a version before
1.11 is named `keepia Archive`: it keeps that name and keeps working, and
the commands here then take `-Identity "keepia Archive"`.

At most two journal addresses work at a time; a new one revokes one that
is already expiring. Journal addresses rotate apart from the account's SMTP
secrets: neither works as the other. **Revoke** ends one at once, after
asking; reports to it then get `550` and go to the alternate journaling
mailbox, from where the import still takes them. Locking the account's
owner or moving the account to another user does not stop its journal
addresses: rotate them with `--grace 0` (*No, revoke it at once*) when
someone who knows one should no longer deliver. Any admin can revoke them
on the Users page.

### Fills

A [fill](#bring-in-the-mail-from-before-journaling) reads a mailbox over
IMAP with a password; Exchange Online's mailboxes need sign-in with
Microsoft, which fills do not have. For the mail from before journaling,
add the mailboxes as accounts that
[sign in with Microsoft](./accounts.md#sign-in-with-microsoft-or-google):
snapshots, each an account of its own next to the journal (a message in
both is [stored twice](#two-copies-of-one-message)). Or import an export
of the mailboxes as `.eml` files, an mbox or a Maildir with
[`import --journal`](./importing.md#into-an-smtp-account), which leaves out
what the account received through journaling.

## Exchange Server (on premises)

Exchange Server (2016, 2019, Subscription Edition) journals like Exchange
Online: a journal rule sends a journal report of every message, with the
original attached, to an outside address, and a send connector delivers it
to the archive's SMTP port. The archive reads the report as in
[Exchange Online](#exchange-online). What differs:

- **The sender is your own server**, not Microsoft's: the operator lists
  its address in place of Microsoft's ranges.
- **You choose the port**: a send connector has a port setting, so the
  hosted port 587 works; port 25 is not needed.
- **Exchange Server retries for 2 days** by default, not 24 hours.
- **The alternate journaling mailbox** may be a mailbox of your own
  Exchange organisation, unlike in Exchange Online.

```text
 Exchange Server ──journal report──► archivum :587 ──► smtp account
   journal rule        (journal-…@archive.customer.example)
   send connector
       │
       └── reports it could not deliver ──► alternate journaling mailbox
                                            └──► import --exchange-reports
```

### What was checked

Not checked against a running Exchange Server: no test server was
available. The guide is written from Microsoft's documentation for Exchange
Server 2016, 2019 and Subscription Edition, and the format is the one
Microsoft documents for Exchange Server and Exchange Online alike:

- Microsoft's journaling overviews for Exchange Server and for Exchange
  Online describe the report in the same words: an envelope journal report,
  with the original message attached unaltered.
- Microsoft's page "Understanding Journal Reports" for Exchange Server 2010
  lists the fields the archive reads (Sender, To, Cc, Bcc, Recipient,
  Expanded, Forwarded) and the header `X-MS-Journal-Report`,
  and Microsoft says journaling in Exchange Server 2016 and 2019 is
  basically unchanged from Exchange Server 2010.
- The archive's tests build reports in that documented format, with
  made-up addresses (8bit, base64 and quoted-printable, an `.eml`
  attachment, a missing closing boundary, more than 10 000 recipients), not
  captures from a server.
- A report the archive does not recognize loses nothing: it is stored as
  received, without envelope recipients, and logged as
  `smtp journal report not recognized, stored as received`.

Microsoft says that premium journaling (journal rules) needs Exchange
Enterprise CALs.

### How the archive accepts an Exchange Server

Exchange Server delivers to a **journal address**, **without a login**,
over `STARTTLS`, from an address listed in
`ARCHIVUM_SMTP_MICROSOFT_NETWORKS`. The archive offers TLS 1.2 or
newer: an Exchange server with TLS 1.2 turned off keeps the reports
queued.

- **No SMTP secret on this connector.** A login cannot be combined with a
  journal address: with a login, mail to a journal address gets `451`
  (`4.7.1`), and a report sent with a login to an ordinary address of the
  account is stored whole, unopened, without the report's recipients. Give
  the send connector no login; an
  [SMTP secret](#log-in-with-an-smtp-secret) is for Postfix.
- **The journal address is the secret**, as with Exchange Online:
  `journal-` and 52 characters from a-z and 2-7, in any case. Whoever knows
  it and connects from a listed address can hand over mail for the account
  (see [The SMTP server](../reference/security.md#the-smtp-server)).
- **What stays open.** The listed address is your server's, or, behind
  NAT, that of every device behind it: any of them that knows the journal
  address can deliver to the archive directly, past Exchange. And every
  sender whose mail that server relays to the journal address can deliver
  to the account. That includes mail from outside to any address the
  contact carries in your own domains: Exchange accepts it, resolves it to
  the contact and relays it to the journal address, so the sender need not
  know the journal address. The archive stores what arrives: a message
  that is not a journal report as received, a made-up report with the
  envelope it names. So the Exchange admin gives the contact no address
  but the journal address, hides it from the address lists, and may
  restrict who can send to it (step 1 below).

### What the operator does for an on-premises server

1. **Turn the path on** with the hosted port and the server's address, in
   the instance's `.env`:

   ```sh
   ARCHIVUM_SMTP_LISTEN=:2525
   ARCHIVUM_SMTP_HOSTNAME=archive.customer.example
   ARCHIVUM_SMTP_TLS_CERT=/tls/fullchain.pem
   ARCHIVUM_SMTP_TLS_KEY=/tls/privkey.pem
   ARCHIVUM_SMTP_MICROSOFT_NETWORKS=203.0.113.10
   ARCHIVUM_SMTP_MAX_SIZE=64M
   SMTP_BIND=0.0.0.0
   SMTP_PORT=587
   COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml
   ```

   The first lines are those of
   [The hosted SMTP port](./operations.md#the-hosted-smtp-port);
   `docker-compose.smtp25.yml` is only for Exchange Online. In short:

   - **The address.** `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` takes the
     server's address; several addresses or ranges are comma-separated.
     It is the address the connection arrives from: behind NAT, the NAT
     address; with several Mailbox servers, the address of each server that
     sends through the connector (see *The real client address* under
     [The hosted SMTP port](./operations.md#the-hosted-smtp-port)). Never
     list the address of a proxy, a load balancer or the Docker gateway:
     everyone who connects through it would then be listed. If the
     archive's host name has an AAAA record, list the server's IPv6
     address too.
   - **Not with `builtin`.** `builtin` cannot be combined with other
     addresses (`builtin,203.0.113.10` is refused). An instance that also
     takes Exchange Online's reports lists Microsoft's Worldwide ranges
     itself next to the server's address, from row 10 of the page linked
     in [Exchange Online on port 25](./operations.md#exchange-online-on-port-25).
     Ranges copied by hand are no longer updated with each release: watch
     that page's change log.
   - **The host name and the certificate.** `ARCHIVUM_SMTP_HOSTNAME`
     is the domain of every journal address and the name the send connector
     checks in the certificate. The certificate must chain to a root the
     Exchange server trusts.
   - **The allowlist.** With `ARCHIVUM_SMTP_ALLOWED_NETWORKS` set, it
     must contain the server's address too, or the server gets `554`; the
     archive logs `smtp microsoft networks not covered by the allowlist` at
     start.
   - **Log hints that name Exchange Online** apply here too: the hint
     `Exchange Online cannot deliver from these ranges` of that warning, and
     `smtp hostname not set` at start.
   - **The message size.** Use the rule of
     [Exchange Online](#exchange-online): at least the organisation's
     largest message × 1.37 plus 1 MiB; a larger report gets `552`. It is
     taken over from Exchange Online, not measured on Exchange Server.
   - **Connections.** Exchange Server opens up to 40 connections to one
     domain by default (`MaxPerDomainOutboundConnections`), the archive
     takes at most 8 from one address and 16 in all. More get `421`, which
     Exchange Server retries; how its queue handles that while other
     connections deliver was not checked. If the log often shows
     `smtp connection refused` with the reason
     `too many connections from this address` for the server's address,
     raise `ARCHIVUM_SMTP_MAX_CONNS_PER_ADDR`.

2. **Create the account and its journal address** as for
   [Exchange Online](#exchange-online), step 2, and hand the address to the
   Exchange admin over a safe channel. Take only the address: the lines the
   account's page and the dialog show are for Exchange Online.

### What the Exchange admin does

In the Exchange Management Shell, with the archive's host name and the
journal address:

1. **A mail contact for the journal address, with no other address and
   hidden from the address lists:**

   ```powershell
   # Exchange Management Shell
   New-MailContact -Name "archivum" -ExternalEmailAddress "journal-…@archive.customer.example"
   Set-MailContact -Identity "archivum" -EmailAddressPolicyEnabled $false -EmailAddresses "SMTP:journal-…@archive.customer.example" -HiddenFromAddressListsEnabled $true
   Get-MailContact "archivum" | Format-List EmailAddresses,HiddenFromAddressListsEnabled
   ```

   A journal rule may send to a contact, and the reports may go to an
   outside archiving service. The second line does two things that
   `New-MailContact` cannot:

   - **No address in your own domains.** Email address policies apply to
     a contact by default and usually give it an address such as
     `archivum@customer.example` next to the journal address. Mail
     from anywhere to that address would reach the archive account
     without knowing the journal address. `-EmailAddressPolicyEnabled
     $false` takes the contact out of the policies, and `-EmailAddresses`
     with one `SMTP:` address replaces all its addresses with the journal
     address.
   - **Hidden.** The address is the secret, and a contact is shown in
     every user's address book by default. Hiding removes it from the
     address books only: directory queries, Exchange admins and the
     Exchange logs still show it. So the restriction on who may send to
     the contact (below), not the hiding, would be the real control.

   The third line must show only the journal address under
   `EmailAddresses` and `True` for `HiddenFromAddressListsEnabled`. These
   lines are written from Microsoft's documentation and were **not
   checked** on a server.

   Microsoft recommends that a journaling mailbox accept messages only from
   the Microsoft Exchange recipient; restricting the contact the same way
   (`Set-MailContact -AcceptMessagesOnlyFrom`) may be a further measure, but
   whether Exchange then still delivers its own journal reports to the
   contact was **not checked**.

2. **A send connector to the archive:**

   ```powershell
   New-SendConnector -Name "archivum" -AddressSpaces archive.customer.example -DNSRoutingEnabled $false -SmartHosts archive.customer.example -Port 587 -SmartHostAuthMechanism None -RequireTLS $true -TlsAuthLevel DomainValidation -TlsDomain archive.customer.example -SourceTransportServers "EX01","EX02" -MaxMessageSize 64MB
   ```

   - It sends mail for the archive's host name to the archive, on the port
     the operator published, only over TLS and only to a server whose
     certificate is valid for that name (`-RequireTLS $true -TlsAuthLevel
     DomainValidation -TlsDomain`). So the journal address never crosses
     the network in clear text, and nobody can pose as the archive.
   - `-SmartHostAuthMechanism None`: no login (see above). Do not give it
     `-AuthenticationCredential`.
   - `-SmartHosts` needs `-DNSRoutingEnabled $false`, and the name must
     resolve from the Exchange servers.
   - `-SourceTransportServers` names the servers that send through it:
     exactly those whose addresses the operator listed.
   - **The message size.** Microsoft's pages name different defaults for
     a send connector. Set `-MaxMessageSize` to at least the archive's
     `ARCHIVUM_SMTP_MAX_SIZE`, and check it with
     `Get-SendConnector "archivum" | Format-List MaxMessageSize`.

3. **The journal rule** (premium journaling):

   ```powershell
   New-JournalRule -Name "archivum" -JournalEmailAddress "archivum" -Scope Global -Enabled $true
   ```

   It sends a report of every message (`-Scope Global`) to the contact.
   Give `-Enabled $true`: Microsoft's pages disagree on whether a new rule
   is on. `-Scope Internal` or `External`, or `-Recipient` for one mailbox
   or group, journal less. In the Exchange admin center the same rule is
   under **Compliance management → Journal rules**, with the contact as
   **Send journal reports to**.

4. **Or standard journaling**, without journal rules, per mailbox
   database:

   ```powershell
   Set-MailboxDatabase -Identity "Sales Database" -JournalRecipient "archivum"
   ```

   For the whole organisation, every mailbox database on every server.

5. **The alternate journaling mailbox:**

   ```powershell
   Set-TransportConfig -JournalingReportNdrTo "alternate-journal@customer.example"
   ```

   It takes, as the attachment of a bounce, every journal report of the
   organisation that could not be delivered. Use a dedicated mailbox that
   is no user's, **outside the archive**, which may be what refused the
   reports, and large enough for the organisation's largest message.
   Someone must watch it: a report is lost only if this mailbox rejects it
   too, or, possibly, if it expires in the queue (see *Retries* below). Once set, it can be changed but not removed. See
   [What the tenant's admin does](#what-the-tenants-admin-does), item 1.

6. **Check it:**

   ```powershell
   Get-JournalRule | Format-Table -Auto Name,Recipient,JournalEmailAddress,Scope,Enabled
   Get-TransportConfig | Format-List JournalingReportNdrTo
   ```

   Then send a message through a journaled mailbox. The archive's log
   shows `smtp message received` with `journal-…` and the address's last
   four characters, the account's page shows when it last received a
   message, and the message view shows the message with its envelope.

### Answers, retries and refused reports on premises

The archive answers as in
[Answers and the 24-hour limit](#answers-and-the-24-hour-limit). On
premises:

- **Retries.** Exchange Server keeps a deferred report in its queue and
  retries until the message expiration time of its transport service
  (`MessageExpirationTimeout`, 2 days by default). A `5xx` sends the report
  to the alternate journaling mailbox at once. A report that expires while
  no alternate journaling mailbox is set cannot be recovered, and Microsoft
  does not say whether one that expires after being deferred reaches that
  mailbox. Treat the retry time as the limit: raise the quota or free space
  within it ([Storage limits](#storage-limits)).
- **Getting the reports back.** Export the alternate journaling mailbox
  and import it with `./archivum import NAME --exchange-reports`, as for
  Exchange Online (see
  [Answers and the 24-hour limit](#answers-and-the-24-hour-limit)) and in
  [Exchange Online reports from the alternate journaling mailbox](./importing.md#exchange-online-reports-from-the-alternate-journaling-mailbox).
  This was not checked against a bounce of Exchange Server. The import
  takes the journal address from the bounce's `Original-Recipient` or
  `Final-Recipient`, else from the report's `To:`. If an on-premises bounce
  names another address there, for example one in your own domain, the
  import lists the report as `no journal recipient` or
  `another journal address` and ends `partial` (exit code 1). Nothing is
  lost: the bounce stays in the mailbox.
- **Outlook's Resend.** Microsoft recommends **Resend this message** on
  the bounces in the alternate journaling mailbox. On premises the resent
  report leaves through the same connector from the listed address, so the
  archive takes it; the `451` that Exchange Online's **Send Again** gets
  does not apply. How the archive stores a resent report was not checked:
  unwrapped if it recognizes the report, otherwise stored as received, with
  the journal address in its headers. The import is the better way.

### Stored, monitored and rotated like Exchange Online

- **What is stored** is the same: see [What is stored](#what-is-stored). A
  message that several journal rules or mailbox databases journal arrives
  in several reports, which merge as described there. A mailbox that is
  also archived over IMAP is stored twice (see
  [Two copies of one message](#two-copies-of-one-message)).
- **Monitoring.** The archive's side is that of
  [Monitoring Exchange Online](#monitoring-exchange-online), with your
  server's address as `client_ip`. On the Exchange side, watch the
  alternate journaling mailbox and the Exchange servers' queues for the
  archive's host name, in place of the message trace.
- **Rotation** works as in [Rotation](#rotation), but the journal rule
  points at the contact, so change the contact's address within the grace
  period:

  ```powershell
  Set-MailContact -Identity "archivum" -ExternalEmailAddress "journal-…@archive.customer.example"
  Get-MailContact "archivum" | Format-List EmailAddresses,HiddenFromAddressListsEnabled
  ```

  A contact created before 1.11 is named `keepia Archive`; use that name
  for it. The second line checks that only the new journal address is listed under
  `EmailAddresses` and that the contact is still hidden. With the policies
  off, Microsoft does not say whether `-ExternalEmailAddress` also changes
  the contact's primary address: if `EmailAddresses` still shows the old
  journal address, set `-EmailAddresses` to the new one as in step 1 of
  [What the Exchange admin does](#what-the-exchange-admin-does).
- **The mail from before journaling:** see
  [Bring in the mail from before journaling](#bring-in-the-mail-from-before-journaling).

## Bring in the mail from before journaling

Journaling covers mail from the moment it is switched on. What the mailbox
already holds comes into the same account with a one-time **fill** from IMAP.
A fill can also [keep importing](#keep-importing-recurring-fill) what shows
up in the mailbox later.

In the web UI, **Import existing mail from IMAP** is in the smtp account's
row menu on the Accounts page and under *Imports from IMAP* on the account's
page (also offered right after creating the account). It opens the import
form as a page of its own. The form takes the IMAP server and login, checks
the login and lists the folders; trash and spam folders start unticked. The
cut-off is optional. A server in your own network must be allowed by the
operator first, see [Login checks](../reference/security.md#login-checks).
The form shows the first message the account received
over SMTP, as a check that journaling works.

![The import form of the smtp account "journal": IMAP server, login and cut-off](../public/screenshots/fill-form.png)

On the command line:

```sh
./archivum account fill journal --host imap.example.com --username alice@example.com --exclude Junk
```

The password is asked for (or read with `--password-stdin`) and kept,
encrypted, only while the fill runs. The command prints the first message the
account received over SMTP and then the progress per folder. It is not a
sync: nothing is fetched again afterwards, unless the fill
[keeps running](#keep-importing-recurring-fill), and the account stays
*complete (SMTP)*.

**Where the mail goes.** An smtp account has one folder, `JOURNAL`. The fill
writes into it too, whatever the IMAP folder: a message filed in `INBOX` and
in `Clients/Miller` is stored once, and the archive's folders do not follow
the mailbox's. What arrived over SMTP has an envelope; imported messages have
none, so BCC recipients are unknown for them. The message view says so in an
**Origin** section, with the mailbox the message was imported from, such as
"Imported from IMAP: alice@example.com".

![A message the fill copied: found in the journal's JOURNAL folder and in the work account; the origin section names the mailbox it was imported from](../public/screenshots/fill-origin.png)

Fills started before this layout wrote into folders of their own,
`PREFIX/<IMAP folder>` (such as `alice@example.com/INBOX`). Those folders
stay, and such a fill, resumed, finishes there. `--prefix` (`folderPrefix` in
the API) is no longer accepted. An old fill with the prefix `JOURNAL` has
folders such as `JOURNAL/INBOX`, which the folder column shows below the
journal folder; that is only how they are displayed.

**Which messages.** The journal copy and the mailbox copy of a message differ
in their `Received:` lines, so the archive cannot match them by content. The
fill decides by the time the mailbox received a message (its INTERNALDATE)
and by whether the account received the same message over SMTP. `C` is the
cut-off, now by default; `--before` sets an
earlier one (`2026-06-01` for midnight UTC, or RFC 3339 with an offset).

| INTERNALDATE | Fill |
|---|---|
| before `C` plus one hour | imported, unless the account received the same message over SMTP (see below) |
| from `C` plus one hour on | left to journaling |

- The hour covers clocks that differ and mail that was delivered late.
- The check for the same message runs on every message, so a test message,
  copies the archive refused or a late start of journaling cause no gaps,
  and usually no second copy.
- **Still stored twice:** a journaled message the check cannot recognise (see
  below). It is imported anyway; a duplicate is better than a gap.
- **Not stored:** mail that arrives after an earlier `--before` while
  journaling is not set up yet. With the default cut-off, nothing.
- Trash and spam folders are refused unless excluded, or confirmed with
  `--confirm-folders`.

**The same message.** A mailbox message counts as received over SMTP only
when a message the account received over SMTP has all of these:

- the same `Message-ID`;
- the same `Date` as a point in time, to the second: `Mon, 1 Jun 2026
  12:00:00 +0200` and `1 Jun 2026 10:00:00 GMT` are the same;
- the same sender addresses in `From`, ignoring upper and lower case and the
  display name;
- the same `Subject` after decoding (`=?UTF-8?…?=`) and joining folded lines;
  upper and lower case count. An empty `Subject` matches an empty one.

Anything else is imported, because a duplicate is better than a gap. Up to
version 1.5.1 the `Message-ID` alone decided, so a sender could keep a
mailbox message out of the archive by sending a forged message with its
`Message-ID` to the journaled address.

- **Stored twice:** a message without a `Message-ID`, without a `Date` that
  can be read or without a `From`; a message whose journal copy a gateway
  changed, for example an `[EXTERNAL]` tag added to the `Subject`; and mail
  journaled by an older version that stored one of these values differently.
- **Still left out:** a message that matches on all four counts as the same
  message even if its body differs. Anyone who has a copy of a mailbox
  message (its sender or another recipient) and so knows its exact
  `Message-ID`, `Date`, `From` and `Subject` can still keep it out.

**After upgrading to 1.5.2.** Fills and imports that ran before are not
checked again by themselves: nothing reads a mailbox again unasked, and an
ended fill does not ask for its password again. A message an earlier fill
left out because of a forged journal copy stays missing until you check
again, in one of two ways:

- Start a new one-time fill of the mailbox with the cut-off of the earlier
  fill (`--before`). It downloads every message before the cut-off again;
  what the earlier fill imported is recognised as already there and not
  stored a second time.
- Or switch an ended one-time fill on with **Keep importing new mail**, or
  `./archivum account fill journal --keep-running`. Its first run scans the
  mailbox again from the start, and what the fill imported before is
  recognised without downloading it. Stop it afterwards with **Stop
  importing** if it should not keep running.

A recurring fill uses the new rule from its next run on, for the messages it
has not decided yet; to check the older ones, stop it and start a new
one-time fill as above. Run an `import --journal` again on the same files to
check them again. Either way, mail an earlier version recognised as
journaled but which the new rule does not (see *Stored twice*) is stored a
second time.

**Several mailboxes** journaled into one account get one fill each, one after
another, all into `JOURNAL`; the origin section tells which mailbox a message
came from.

**Interrupted or failed.** In the web UI, **Resume import** on the account's
page continues a failed, partly failed or cancelled fill (see below). On the
command line, Ctrl-C stops the fill; `./archivum account fill journal --resume`
continues it where it stopped (the password is asked again), and so does a
fill whose folders partly failed. `--cancel` stops a fill that another
process runs. `./archivum account fill journal` lists the fills with their counts:
scanned, imported, after the cut-off, journaled, already there and deleted by
retention; the account's page shows the same. *Deleted by retention* counts
messages that retention or an account purge deleted from this account or
another account of its customer group, and that would already be expired in
`JOURNAL` (see [Deletion](../reference/cli.md#deletion)); what other groups
deleted does not count.

**From the web server.** A fill started in the web UI (or the
[API](../reference/api.md#fills)) runs in the web server's background, one at a
time and apart from the scheduled syncs. The account's page shows its
progress per folder under *Imports from IMAP*, with **Cancel import**; after
a failed, partly failed or cancelled fill it shows the error and **Resume
import**, which asks for the password again. The folder column marks the
account as importing meanwhile. A fill the web server was running when it
stopped keeps its encrypted password and continues at the next start. So
does a fill whose command-line process died without Ctrl-C: the web server
picks it up within a minute.

**From files (piler, mbox, Maildir).** Mail that is no longer in an IMAP
mailbox, such as a [piler](./importing.md#piler-into-a-journaled-mailbox)
export, goes into the same account with `import --journal`, which the
operator runs with the files handed over, with the rules of a fill: what
the account received over SMTP is left out by the same check, and the origin
section says "Imported from files: LABEL". See
[Into an smtp account](./importing.md#into-an-smtp-account).

```sh
./archivum import journal --journal --format eml --from /import/piler-alice --label piler
```

**Retention.** A rule on the folder `JOURNAL`, or an account-wide one, covers
journaled and imported mail alike. Folders of older fills are covered by an
account-wide rule or by rules of their own. See
[Retention](./retention.md#smtp-accounts-with-a-fill).

### Keep importing (recurring fill)

Some mail never passes the journal: mail of an old address at another
provider that the user later moves into the journaled mailbox, mail sent
from another account and filed there, or copies lost during an outage. A
one-time fill has run by then. A **recurring fill** goes on: tick **Keep
importing new mail** in the import form (unticked by default) and choose how
often, or on the command line:

```sh
./archivum account fill journal --host imap.example.com --username alice@example.com --exclude Junk \
  --keep-running --interval 12h
```

The first run happens right away (on the command line in the foreground);
afterwards the web server runs it on its schedule.

A recurring fill has no cut-off: a message is imported once it is two hours
old and the account did not receive the same message over SMTP. A younger
message waits for the next run, because its journal copy may still be in the
mail server's queue. How the fill decides in detail, what it does after a
restart of the web server, with moved, deleted and new folders, its interval
and counts, health and alerts, and retention are in the reference under
[`account fill`](../reference/cli.md#account-fill).

**Stop importing** on the account's page, or
`./archivum account fill journal --cancel`, stops the fill and deletes its password;
what it imported stays. **Resume import**, or `--resume`, asks for the
password and makes it keep running again; a fill that fails at login gets its
new password the same way. An ended one-time fill has **Keep importing new
mail** on the account's page, or `./archivum account fill journal --keep-running`,
which turns it into a recurring one. Change how often it runs on the
account's page, or with `./archivum account fill journal --interval 24h`.

## Two copies of one message

A message that is also in an IMAP account is usually stored twice: the copy
in the mailbox carries one more `Received:` line, added by the server that
delivered it there, so its bytes differ. Search finds both. The same is true
for mail imported from piler into an import account. A
[fill](#bring-in-the-mail-from-before-journaling) and
[`import --journal`](./importing.md#into-an-smtp-account) avoid this inside an
smtp account by checking the `Message-ID`, `Date`, `From` and `Subject` (see
[The same message](#bring-in-the-mail-from-before-journaling)).
