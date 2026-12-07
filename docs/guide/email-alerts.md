# Email alerts

Admins can get alerts by mail: when the syncs of an account or the runs of
a [recurring fill](./journaling.md#keep-importing-recurring-fill) keep failing
and when they work again, when mail was
[deleted on the server](./syncing.md#alert-for-mail-deleted-on-the-server) in
bulk, and when the [storage](./operations.md#storage-and-quotas) of the
instance or of a customer group changes its state (`warn`, `full`,
`overflow`, back to `ok`) or the data disk falls below its free-space
reserve (`disk_low`).

Alert mail goes to **admins only**: each admin sets one address and
confirms it. Account owners and other members of a customer group get no
alert mail; they see a [banner](./web-ui.md#sync-problems) in the web UI. A
[webhook](./operations.md#webhook-alerts) can run beside alert mail, for a
pager or a monitoring tool; the two are independent.

## Turning it on (operator)

Alert mail goes through a mail relay that the operator sets in `.env`, with
its password in a file (see [Configuration](../reference/configuration.md)):

```sh
KEEPIA_ARCHIVE_MAIL_URL=smtps://alerts@relay.example.com:465
KEEPIA_ARCHIVE_MAIL_PASSWORD_FILE=/secret-key/mail.password
KEEPIA_ARCHIVE_MAIL_FROM=keepia Archive <archive@example.com>
```

Put the password on one line in `secret-key/mail.password` (Compose mounts
that directory read-only as `/secret-key`), readable only by the container
user (`chmod 0400`), then restart the web server
(`docker compose up -d web`) and check the relay:

```sh
./ka notify mail-test --to you@example.com
```

Without `KEEPIA_ARCHIVE_MAIL_URL` there is no alert mail, and the profile has
no **Notifications** tab. See [Email alerts](./operations.md#email-alerts) in
the Operations guide for what the relay must offer.

## Your address (admins)

In your [profile](./users.md#your-profile), on the **Notifications** tab:

1. Enter the address and click **Send code**. A 6-character code is mailed
   to it.
2. Enter the code within 30 minutes and click **Confirm address**.

Until the code is entered, the address gets no alert mail. A code can be
entered 5 times; at most 3 codes are sent per hour. **Send a new code**
sends another one.

To change the address, enter the new one and click **Send code**. The new
address waits beside your confirmed one, and the tab shows both: alert mail
keeps going to the confirmed address until you enter the new address's
code, which then replaces it. A typo, or a relay that refuses the code
mail, so never costs you alert mail. **Cancel new address** drops the
waiting address and keeps the confirmed one.

**Remove address** removes both addresses and stops alert mail to you at
once. If you change the address because the old mailbox is no longer
yours, remove the address first: until the new address is confirmed, the
old one keeps getting alert mail, with the names of accounts, owners and
groups. Setting, confirming, cancelling and removing an address are written
to the [audit log](./audit-log.md), without the address.

![Profile page, tab Notifications with a confirmed address](../public/screenshots/profile-notifications.png)

If the relay refuses your address as unknown (a reply `5.1.x`), it is
marked unconfirmed: a banner above the mail and the tab say so, and the
address gets no alert mail until you confirm it again. Other refusals of
the relay leave it confirmed; the operator finds them in the log.

## What a mail says

One mail per change and admin, in your UI language (German or English;
with **Automatic** the language of the browser when you set the address,
otherwise English). For example:

> **keepia Archive: storage of group "Müller GmbH" at 82 %**
>
> Storage of customer group "Müller GmbH" reached the warning level since
> 2026-11-12 08:30 UTC: 41.0 GiB of 50.0 GiB (82 %) used.
>
> Customer group: Müller GmbH
> Event ID: storage:4:2
> Open: https://archive.example.com

A mail names accounts, their owners and customer groups, with a link to the
web UI (`KEEPIA_ARCHIVE_PUBLIC_URL`). It never contains error texts, IMAP user
names, folder names, server names, subjects or addresses from mail. Times
are in UTC. The event ID is the one the
[webhook](./operations.md#webhook-alerts) uses.

Where the link of a mail about an account leads depends on whose account it
is:

- **Your own account:** the account on your **Accounts** page, which shows
  the error (and, after mail was deleted on the server, the messages gone).
- **Another user's account**, also one shared with you: the owner's page
  under [Users](./users.md), which shows how many of the owner's accounts
  keep failing. The error itself is shown only to the owner, on their
  accounts page, and the mail says so. A mail about mail deleted on the
  server links to the web UI.

Each change is mailed once to every admin with a confirmed address: a
webhook that fails and retries does not repeat it, and `warn`, `ok` and
`warn` again, each seen by the archive, are three mails. Mail keeps its own
record of what it announced: while the webhook fails, recoveries and new
changes are still mailed when they happen, and nothing is mailed twice or
for a change that was undone before the archive looked (a group at `warn`
and back at `ok` within half a minute gets no mail). Storage is mailed
again only when its state differs from what the last mail said: a change
and its reversal between two looks send nothing, also when they happen
after an earlier mail (`warn` mailed, then `ok` and `warn` again unseen:
no mail). Where the archive looks only at the end of `./ka sync` (cron),
"between two looks" means between two runs.

When alert mail is first turned on, the first mails tell the current
state once: accounts and recurring imports that keep failing, storage that
is not at `ok`, and mail deleted on the server within the last 24 hours.
Nothing at `ok` is announced. Until an admin confirms an address nothing
is sent at all, and the first admin to confirm one gets only the changes
after that. Whether you still get it is checked when the
mail is sent: an admin who was demoted, locked or removed meanwhile gets
nothing; an admin whose new address waits for its code gets the mail at
the confirmed address.
