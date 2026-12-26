# Web UI and search

Your operator gives you the address of the instance and your login. Log in
with your user.

The header holds the logo and app name (a link to all mail), the menu button
on smaller screens (see [Layout](#layout)) and, on the right, your actions.
On a large screen with a mouse these are four icons, each named in a
tooltip when you point at it or reach it with <kbd>Tab</kbd>: your
[profile](./users.md#your-profile) (with your name), **Keyboard shortcuts**, the
light/dark switch and **Log out**.

![The header's icons, with the tooltip of the profile icon](../public/screenshots/header-actions.png)

On phones, touch screens and narrow windows, the person icon opens the user
panel instead: your name and the same four entries, each with its icon
beside the text; a tap outside it or <kbd>Esc</kbd> closes it. If signing
out fails (server unreachable or an error), you stay signed in, an error
under the header gives the reason, and **Log out** tries once more.

<img src="../public/screenshots/user-panel.png" alt="The user panel on a phone, opened from the person icon" width="320">

The navigation on the left lists **All mail**, **Only in archive** (once
there is such mail), [Accounts](./accounts.md), **Log** (your
[audit log](./audit-log.md)) and **Profile**; admins also find [Users](./users.md)
(with the [customer groups](./users.md#customer-groups) once there are two or
more, and the [SMTP secrets and journal addresses](./users.md#managing-users)
of every smtp account once there are any) and [Retention](./retention.md) there and see everyone's log entries. On a
large screen the navigation is a narrow column of icons that shows its
labels on hover or focus.

![The three-column mail view](../public/screenshots/mail-light.png)

## Layout

- **Folders:** the column next to the navigation lists each account with
  its folders and message counts. A count is the number of distinct
  messages in the folder, as in its list; messages no longer on the server
  still count. Next to an account its state shows: *receiving* (smtp),
  *failing*, *removed*, *disabled*, *imported*, *syncing* while an IMAP
  account syncs, or *importing* while mail is imported into another
  account. **All folders** under an account lists all of its mail. Accounts
  other users [shared](./users.md#shared-accounts) with you follow your own,
  named with their owner (`info · anna`) and without a sync state, which is
  the owner's business. Once a [reconcile](./syncing.md#reconcile) found
  messages deleted on all your servers, **Only in archive** in the
  navigation lists them with their number; such a message carries the tag
  *Only in archive* in every list, also inside a conversation.

  Folders form a tree, split at the server's hierarchy delimiter (`/` or
  `.`): `Archive/2024` shows as `2024` under `Archive`, with the full name as
  tooltip. A parent that is only part of a path has no count. The arrow next
  to an account or parent folder collapses or expands it; clicking the name
  still selects it. The arrow keys move through the tree; **Collapse all**
  and **Expand all** act on the whole column. A collapsed parent shows the
  sum of the counts below it in italics (a message in two of those folders
  counts twice). Opening a folder inside a collapsed one, for example from a
  link, expands its path. The state is remembered per user in this browser,
  so a shared browser keeps listing your account names and folder paths
  after you log out. After an upgrade, an account's folders form a tree from
  its next sync; until then, and for removed accounts, the list stays flat.

  The column's width is yours to set, from 12 to 28 rem (192 to 448 pixels
  at the default font size); narrower desktop windows cap it so the message
  keeps room, and your width comes back on a wider window. Drag the handle
  on the right edge, or focus it: the left and right arrow keys change the
  width, **Home** and **End** set the narrowest and widest, **Enter**
  collapses the column, and a double-click resets the width. The button
  next to **Folders** at the top also collapses the column to a narrow rail
  of account labels (a dot marks an account with sync problems) and expands
  it again. Width and state are remembered per user in this browser.
- **Message list:** newest first, with search at the top; more messages
  load as you scroll. A line above the list counts what is loaded ("42
  messages", "More than 50 matches" while more can load). Sticky headings
  group the messages by date: **Today**, **Yesterday**, **This week** (from
  Monday), **This month**, then the month for earlier months of this year
  and the year before that. When a search finds nothing, **Clear search**
  empties it and **Search all mail** repeats it outside the selected account
  or folder.
- **Message:** headers, where the message was found (every account and
  folder), attachments and the body. A place marked *renumbered* is from
  before the server renumbered that folder; the message is listed there
  again under its new number if it is still on the server. A place marked
  *no longer on the server* (amber, with the date it was last seen) was
  deleted there; the archive keeps the message. A tap, click, **Enter** or
  **Space** on a marked place shows its explanation; **Escape** or a click
  elsewhere closes it.

Above an open message, the arrows go to the previous and next message of
the list, with the position between them ("3 of 42"; "3 of 42+" while more
can load). At the end of what is loaded, the next arrow loads more. Paging
adds no history entries.

Everything you select is part of the URL, so the back button, reloads and
bookmarks work. Back after paging returns to the list, not to the previous
message.

The interface behaves like an app: the page does not bounce or reload when
you pull past its end, a double tap does not zoom (pinching does), and lists
and panes scroll on their own. The navigation, the buttons and the message
list are not selectable as text, so a long press or double click there
starts no selection; the open message (subject, addresses, date, text) can
be selected and copied. On touch screens, text fields use a larger font, so
the phone does not zoom when you tap into one.

On a tablet or phone, the menu button at the left of the header opens the
navigation over the page; choosing an entry, the button again or
<kbd>Esc</kbd> closes it. The **Folders** button left of the search field
opens the folder column over the list; choosing a folder, a click next to it
or <kbd>Esc</kbd> closes it.

On a phone the list and the message are separate screens. Above the list
the current folder shows, with its account below it, or **All mail**; the
search field takes the full width, and under it the quick filters **Has
attachment** and **Group by conversation**, which one tap turns on or off
(see [Filters](#filters)). An open message fills the screen and scrolls as
one page. The arrow at the top left leads back to the list, the arrows on
the right page through it; this bar stays at the top while you scroll.

The message header on a phone is more compact still: the subject on up to
two lines, then the sender's name and the time (the date for older mail),
and one row of actions (see [Reading mail](#reading-mail)). **Details** and
the conversation are icons there; the conversation's icon shows the number
of its messages. **Details** shows the whole subject, **From** with the
address, **To**, **Cc**, the full **Date**, **Found in**, **Retention** and
the envelope or origin. The conversation opens as a sheet below the top
bar; a tap outside closes it.

<img src="../public/screenshots/mail-phone.png" alt="A message on a phone" width="320">
<img src="../public/screenshots/mail-phone-nav.png" alt="The navigation on a phone, opened with the menu button" width="320">
<img src="../public/screenshots/mail-phone-filters.png" alt="The list on a phone with the quick filter Has attachment selected and a From filter set" width="320">

## Sync problems

When one of your accounts keeps failing to sync (by default three syncs in a
row) or has not synced successfully for two of its sync intervals, a banner
above the mail names it: red for failing, amber for not synced for a while.
**Open accounts** leads to the Accounts page, where the row is tagged
*failing*; the account's page says how often in a row and since when the
sync failed, with the last error under *Last sync*. The banner disappears
after the next successful sync. It refreshes with the account list every 30
seconds; screen readers hear it when the set of failing accounts changes.
Disabled accounts never appear in it.

Admins see only their own accounts by name. For other users' accounts they
get a count ("2 accounts of other users keep failing") and **Show users**,
where each user with failing accounts is marked; only the owner, or the
operator with `./archivum status`, shows which accounts they are. See
[Syncing](./syncing.md#alerts) for what counts as failing.

An admin whose address for [alert mail](./email-alerts.md) was refused by the
mail server sees an amber line "Alert mail to your address was refused"
with **Open profile**: the address gets no alert mail until it is
confirmed again on the profile's **Notifications** tab.

## Storage

When new mail of your customer group is not archived because a storage
limit is reached, a red banner above the mail says so: *New mail is not
being archived; mail deleted on the server meanwhile is not archived.* Your
syncs and imports pause until an admin frees space or raises the quota;
reading and searching go on. The banner does not say which limit was
reached, and nobody but admins sees another group's usage or quota. Each of
your accounts shows its **Size** on its [account page](./accounts.md): the
bytes of its messages at the last count, each message once, where a message
in several accounts counts for each.

Admins see a banner for every limit that is nearly full (amber) or full
(red): the instance, the disk reserve, or a customer group by name; while
only one group exists, it counts as the instance. **Open storage** leads to
the **Storage** page in the navigation, which shows:

- **Instance:** the usage against the instance quota as a bar, the state
  and since when, the free space of the data disk and the reserve, the
  database, the last backup and encryption at rest. The instance quota is
  set by the operator (`ARCHIVUM_STORAGE_QUOTA`).
- **Customer groups** (with two or more): each group's usage against its
  quota, its state, and **Edit quota**. The dialog takes a size in MiB, GiB
  or TiB, or *No quota*; it refuses a quota above the instance quota or
  above 1 EiB and says what the new quota means for the group now, for
  example that its syncs pause at once. Group quotas may add up to more
  than the instance quota; the page then says so. Accounts without an
  owner show as *Without group*.
- **Accounts:** every account with its owner, group, messages, size and
  *Only here*, the bytes no other account holds: what deleting the account
  completely would free.

The accounts and groups are counted every hour, and after purges, deletion
runs, imports and group moves; the page says when the last count ran, and
**Count again** starts one. Between counts a group's figure includes what
was added since and may be slightly too high. The instance figure is
always exact. See [Storage and quotas](./operations.md#storage-and-quotas).

![The Storage page](../public/screenshots/storage.png)

## Only in archive

The [account page](./accounts.md) shows for each IMAP account how many of its
messages are no longer on its server; the number links to them. **Check
server** next to **Sync** syncs the account and compares every folder with
the server right away, skipping folders compared in the last 5 minutes.
Without the button, each folder is compared once a day. See
[Reconcile](./syncing.md#reconcile).

The tag *Only in archive* marks such a message in every list, not only
under **Only in archive**. In an account or one of its folders, the tag
follows that account: a message deleted from its server there shows it,
even while another of your accounts still has a copy.

![A message that is only in the archive](../public/screenshots/only-in-archive.png)

## Reading mail

A message scrolls as one unit, header and text together: the reading pane
next to the list, or the whole page on a phone.

The header is compact: the subject, **From** and **Date**, and one row of
actions. Its icons switch between the HTML and the text version and download
the `.eml`, next to **Load remote images** for HTML mail. At the end of the
row, **Conversation (n)** opens the conversation (see
[Conversations](#conversations)) and **Details** shows the rest: **To**,
**Cc**, **Found in**, **Retention** and the envelope or origin.

HTML mail is shown in a sandboxed frame that grows with the mail: no
scripts, no forms, no plugins. The message scrolls as one page, and links in
the mail work on the first click and open in a new tab. Links from a mail
into the archive itself are blocked where possible, and the server refuses
most of them in any case (see [HTML mail](../reference/security.md#html-mail)).
Content in a declarative shadow root or a `srcdoc` frame is not shown, and
links an SVG picture shows through `<use>` do not open. Mails taller than
any frame (a picture as high as the window) and very long ones keep the
height of the visible area and scroll inside it. HTML mail is rendered like
in other mail clients: with a doctype in standards mode, without in quirks
mode. **Remote images stay blocked** because they tell the sender that you
opened the message (tracking pixels); **Load remote images** allows them
for one message. Images a mail sets through CSS (backgrounds, list bullets)
stay empty even then, and a mail with inline SVG or MathML (pictures or
formulas written into the mail) gets no remote images at all: after
**Load remote images** it shows **Remote images stay blocked for this
message**, with the reason (see [HTML mail](../reference/security.md#html-mail)).
Images embedded in the message (`cid:`) are always shown if
they are PNG, JPEG, GIF or WebP, up to 10 MiB per message; other types such
as SVG, and images past that limit, show as a broken image. In dark mode
the mail keeps its own colors on a white sheet, since most HTML mail is
designed for white.

Plain-text mail keeps its line breaks. Quoted text (lines starting with `>`)
is indented and muted; quotes from the second level on are folded behind
**Show quoted text**. A signature after a `-- ` line is set smaller and
quieter. Web addresses (`http://` and `https://`) are clickable and open in
a new tab.

<!-- screenshot: a plain-text reply with an indented quote, a folded older quote and a signature -->

**Found in** (under **Details**) lists every folder that holds the message,
in your accounts and in accounts shared with you; a shared account's folder
names its owner, for example `info (anna) / INBOX`. For a copy an smtp
account received, an **Envelope** section shows the sender and recipients
the mail server delivered it to, BCC included (not to a user who reads the
journal [by address](./users.md#access-by-address)); for a copy it imported from
IMAP ([fill](./journaling.md#bring-in-the-mail-from-before-journaling)), an
**Origin** section names the mailbox it came from and says that there is no
envelope. Both are folded; a click on the title opens them. Admins also see
**On legal hold** on their own mail when a hold's filter found it, or a hold
without a filter covers it. A message without this mark can still be kept by a
hold.

**Show text** (an icon, its name in the tooltip) switches to the plain-text
version. **Download .eml** (an icon too) saves the original message, which
any mail client opens. For the header on a phone, see [Layout](#layout).

Attachments are tiles below the headers with file type (such as PDF or
DOCX), name and size; on a phone they scroll sideways. A tile is a
download; only PNG, JPEG, GIF and WebP images open in the browser. There are
no thumbnails on purpose: every attachment that is loaded is written to the
[audit log](./audit-log.md) as `message.part`, so previews would log every
attachment of every message you open.

## Search

Type in the search field; results update as you type. Selecting an account
or folder limits the search to it.

| Query | Finds |
|---|---|
| `invoice october` | Messages with both words. |
| `"tax appointment"` | The exact phrase. |
| `invoice OR receipt` | Either word. |
| `invoice -newsletter` | `invoice` but not `newsletter`. |
| `utilities.example` | Part of a subject or sender, also inside words. |

Search covers subject, sender and body text, and the text of attachments:
PDFs, Word, Excel and PowerPoint files (DOCX, XLSX, PPTX), OpenDocument
files (ODT, ODS, ODP), plain text, CSV, TSV, Markdown and HTML. Words are
matched in German and English forms: `invoices` finds `invoice`,
`Rechnungen` finds `Rechnung`. Matches are highlighted in the result
snippets. When only an attachment matches, its name is on a line of its own
("In Lease.pdf:") and the snippet below it comes from its text ("… security
deposit …"); a long name is shortened to that one line and keeps its
extension ("In Residential Lease Agreement….pdf:"), so the snippet keeps its
two lines. With several matching attachments, the first is named. Screen
readers hear the number of results when a search or a further page finishes
loading.

![A search for a word that is only in an attached PDF](../public/screenshots/search-attachment.png)

### Filters

Prefixes in the search field narrow the results. They combine with each
other and with the words around them, and are not case sensitive.

| Prefix | Finds |
|---|---|
| `from:sam` | Messages whose sender's name or address contains `sam`. |
| `to:taxadvisor` | Messages with `taxadvisor` in a To or Cc name or address, or among the envelope recipients of your [smtp accounts](./journaling.md) (BCC included). Bcc headers are not stored. |
| `to:"Jordan Lee"` | Quotes allow spaces. |
| `attachment:lease` | Messages with an attachment whose file name contains `lease`. |
| `has:attachment` | Messages with at least one attachment. |
| `after:2024-01-01` | Sent on or after 1 January 2024. |
| `before:2025-01-01` | Sent before 1 January 2025, so up to 31 December 2024. |

Dates are days in your browser's time zone. If a prefix appears twice, the
last one counts. Anything else stays a search word, for example `subject:`,
an invalid date or a URL.

Recipients and attachment names are found only with `to:` and
`attachment:`, not by plain words: otherwise your own address would match
nearly every message you received.

#### Attachments

The text of attachments is extracted in the background shortly after a
message is stored, newest first; after an upgrade, older messages follow one
at a time (see [One-time steps](./operations.md#one-time-steps)). Until then a
message is found only by its own text. On an instance with several customer
groups, a message that another group's account already holds is extracted
again for your group when it is first stored there, and found by its
attachments shortly after that; once a user of your group can find it that
way, others of the group who receive it can at once. Limits:

- **Words, not parts of words.** Attachment text is matched by words, in
  German and English forms, not by substrings.
- **Each document on its own.** All words of a search must be in the message
  itself (subject, sender, body) or all in one attachment. `invoice Miller`
  with Miller only as the sender and invoice only in the PDF finds nothing;
  `from:miller invoice` does. Exclusions work per document too:
  `invoice -draft` finds a message whose body contains "draft" if one of its
  PDFs contains "invoice" and not "draft".
- **Scans.** Scanned PDFs without a text layer are recognised (OCR) in the
  background, in German and English, after their text extraction: minutes
  to hours after the message is stored, depending on the queue (older
  messages after an upgrade follow, newest first). Until then they are not
  found by their content. An administrator can turn OCR off; scans then
  stay unsearchable.
- **Office files.** Word, Excel, PowerPoint and OpenDocument files are found
  by the text a reader sees: body text, tables, headers, footers and
  footnotes, sheet names and cells, slide text and speaker notes. Excel
  files give numbers as stored, without their format (`1234.5`, not
  `1.234,50 €`), and no dates; OpenDocument spreadsheets give cells as
  shown. Text in hidden sheets, hidden slides or formatted as hidden is
  found too; comments, text deleted with tracked changes, formulas, charts,
  SmartArt, embedded objects and linked files are not. Macros are never run.
- **Protected files.** PDFs and Office files that need a password to open
  have no text to find.
- **Size.** PDFs up to 25 MiB with up to 500 pages, Office files up to 25
  MiB with up to 48 MiB of content once unpacked, other text attachments up
  to 4 MiB, the first 256 KiB of text per attachment and 1 MiB per message
  (spaces the archive adds to very long stretches without one count too, so
  less of such a text is searchable; the same goes for a text with an
  extremely large number of different words), 20 attachments per message. A PDF
  or Office file that takes longer than 15 seconds to read, and the attachments still left when a message has taken
  60 seconds, are not searchable by their content. For scans: the first 50
  pages of a PDF, at most 30 seconds per page, 10 minutes per PDF and 20
  minutes per message; a page that needs more ends that PDF, and the words
  of its earlier pages are kept.
- **OCR accuracy.** Clean, straight printed scans at 200 to 300 DPI give
  most words; faxes, photos, small print and low contrast give fewer.
  Misread words are not found, and recognised text may contain wrong words
  that match a search. Handwriting is not recognised, nor pages scanned
  sideways (unless the PDF marks them as rotated). Columns and tables may
  come out in another order, which matters for words that must be in one
  document. A PDF with a text layer on some pages keeps only that text.
- **Not searched:** the older Office formats (DOC, XLS, PPT), RTF, ZIP
  archives, calendar files and attached emails.

The filter button right of the search field opens the filters over the
list; they start closed on every screen, and the button is marked while a
prefix or grouping is set. They set the same prefixes for From, To or Cc,
the date range and attachments: they write them into the search field, and
prefixes you type show up in them. The URL keeps the whole search, so Back,
reload and bookmarks keep the filters. A click outside the filters, the
filter button or <kbd>Esc</kbd> closes them.

The date range has two fields, **Since** and **Until**; both days count.
Type the dates in your date format (the hint below the fields shows it, for
example `mm/dd/yyyy`), or pick them in the calendar that opens below or above
the field. On a phone, when the keyboard is open, the calendar stays inside
the visible area, month header included. If it then lies over the field you
type in, it hides while you type, so you can read what you type; a tap on
the field shows it again. When the keyboard is open, the field you type in
stays visible. In the search field the range becomes `after:` the
first day and `before:` the day after the last one. A date in **Until**
alone, also after emptying **Since**, shows everything up to and including
that day; emptying **Until** leaves the range open at the end; with both
empty there is no date range. With **Since** empty, a day you pick in the
calendar while **Until** has the focus goes into **Until**, and **Since**
stays empty. A date the field cannot read is put back.
Above the fields, **Any time**, **Last 7 days**, **Last 30
days**, **This year** and **Custom** choose a range in one step: the presets
set only the first day (today counts among the seven and thirty days),
**Any time** removes both dates, and **Custom** keeps them and moves to
**Since**. A range you edit yourself, or one no preset gives, shows as
**Custom**. In the calendar, <kbd>Esc</kbd> closes the calendar first and
then the filters.

![The filters with Last 30 days chosen](../public/screenshots/search-filters.png)

Every set filter also shows as a tag below the search field with its value,
for example `From: sam`; the × on a tag removes that filter and moves the
focus to the next tag. A date range is one tag with both days, for example
`Date: Oct 1, 2026 – Oct 31, 2026`; a range open at one end shows `…`
there, for example `Date: … – Oct 31, 2026`. **Edit filters** after the tags opens
the filters and moves the focus to the field of the first tag, in their
order (From, To or Cc, the date range, attachments, grouping).

On a phone the filters fill the width of the screen. **Has attachment** and
**Group by conversation** are two tags of their own right below the search
field: one tap turns the filter on or off without opening the filters. A
selected one is highlighted, and these two do not show again among the tags
of set filters.

A message has an attachment when a part is marked as one, or when it is a
named file that is not text, such as a PDF that Apple Mail sends inline.
Images embedded in the body (`cid:`) do not count. Messages with
attachments show a paperclip in the list.

![Search with a recipient, a date and a word](../public/screenshots/search.png)

Messages archived by an older version need a one-time `./archivum reindex`, which
the operator runs after such an upgrade, before filters and full-text search
find them; see [Upgrades](./operations.md#upgrades).

### Encrypted accounts

An account can keep its mail encrypted in the database (content
encryption; see [Encryption](./accounts.md#encryption)). Its messages are
then searched by words and the beginnings of words, not by any part of the
text. While a search with words, `from:`, `to:` or `attachment:` covers an
encrypted account (the account chosen, or all accounts when one of yours,
of those shared with you or, for an auditor, of the case is encrypted), a
note above the results says how search differs there:

| Search | In an encrypted account |
|---|---|
| Words, `OR`, `-word`, words in attachments | The same messages as in any account. |
| `"tax appointment"` | Messages with both words, also when they are apart. |
| `-"tax appointment"` | Leaves out messages with both words, also when they are apart. |
| Part of a subject or sender, such as `utilities.example` | Each word of the search must be a word of the subject, or each one a word of the sender, or the beginning of one with at least 3 characters: `utilities` and `util` find `utilities.example`, `ilities` does not. A search with an excluded word (`-word`) finds nothing this way. |
| `from:`, `to:` (also the envelope recipients), `attachment:` | Words and beginnings of words with at least 3 characters: `attachment:strom` finds `Stromrechnung.pdf`, `attachment:rechnung` does not. A word is compared on its first 24 characters. |
| Highlighted snippets, the matching attachment, dates, `has:attachment`, folders, "only in archive" | As in any account. |

![A search for electr in the encrypted account private: the note on how search differs above the result](../public/screenshots/search-encrypted.png)

A search over several accounts treats each message by its own account: a
message in an encrypted and in an unencrypted account shows once, and while
an account's mail is being encrypted, the messages not yet encrypted are
found as before. While the operator renews the keys (`encryption rekey`), a
conversation whose messages are under the old and the new key can show as
two threads in the list until the work is done; opening a message shows the
whole conversation.

**Legal holds** find at least as much with encryption as without. A hold's filter
finds every message of an encrypted account that it finds in an unencrypted
one: it
compares senders, recipients, attachment names and the subject as text, so
`attachment:rechnung` still finds `Stromrechnung.pdf`. For a phrase it finds
more: also the messages with its words apart, and with an excluded phrase
(`-"tax appointment"`) every message the rest of the filter finds. Matching a
hold over an encrypted account needs the archive key: `./archivum hold add` and
`./archivum retention confirm` stop at their start without it and change nothing
(see [Legal holds](./retention.md#legal-holds)).

## Conversations

When a message belongs to a conversation, **Conversation (n)** in its action
row opens the list over the message, oldest first, with date, sender and
subject, and the open message selected. It shows all messages of the
conversation; for a very long one the oldest are left out, and a note says
how many. The message it answers is marked "In reply to", answers to it
"Reply", and the open message "This message". Pick one to open it; a click
or tap outside the list or <kbd>Esc</kbd> closes it. The arrow keys move
through the list. Messages from INBOX and Sent come together here, also from
different accounts.

![A reply with its conversation open over the text](../public/screenshots/conversation.png)

"Group by conversation" in the filters (on a phone also a tag below the
search field) lists one row per conversation: its newest message, with the
number of its messages as a badge. The arrow on the right shows the earlier
ones below it. With a search or filters, a row is the newest message that
matches, the badge counts the matches, and the arrow lists the other
matches. The URL keeps the setting (`group=1`).

![The list grouped by conversation, one conversation expanded](../public/screenshots/grouped.png)

A conversation is found through the `References` and `In-Reply-To` headers
that mail programs add to replies; subjects are not compared. A reply
without these headers starts a conversation of its own. You only see the
messages in your own accounts, also when someone else archived the other
half of a conversation.

In [encrypted accounts](#encrypted-accounts) conversations are found the
same way. With "Group by conversation", a conversation whose messages are
partly in an encrypted and partly in an unencrypted account shows as two
rows, and so does one whose messages are encrypted under two keys, while
they are encrypted again after a key change. **Conversation (n)** in a
message lists all of it.

## Keyboard shortcuts

| Key | Does |
|---|---|
| <kbd>/</kbd> | Moves to the search field. |
| <kbd>j</kbd> | Next message; with no message open, opens the first one. |
| <kbd>k</kbd> | Previous message. |
| <kbd>u</kbd> or <kbd>Esc</kbd> | Back to the list; <kbd>Esc</kbd> also closes the navigation, the folders opened over the page or the user panel (phones and touch screens). |
| <kbd>g</kbd> then <kbd>a</kbd> | All mail. |
| <kbd>?</kbd> | Lists the shortcuts. |

They do not apply while you type in a field (<kbd>Esc</kbd> leaves the
field), while a dialog is open or while the user panel is open (phones and
touch screens). With no
message open, the reading pane points to <kbd>?</kbd>.

On a phone, opening a message moves the focus to its subject, and going back
returns it to the message in the list.

## Install as an app

The UI can be added to the home screen or the dock and then opens in its
own window, without the browser's address bar.

- **iPhone and iPad (Safari):** Share, then **Add to Home Screen**.
- **Android and desktop (Chrome):** **Install** in the browser menu or in the
  address bar.

Browsers offer this only over HTTPS (or as `localhost` on the same
computer), which is how your instance is reached; see
[Network access](../reference/security.md#network-access). The app is the same
web page: it needs the server and stores nothing for offline use.

## Appearance and language

Light and dark mode follow the system. The light/dark icon in the header
(on phones and touch screens: **Switch to dark mode** or **Switch to light
mode** in the user panel) overrides it; on the login page the sun/moon
button does. The choice is remembered in the browser.

The colours are those of the pklnx design system: IBM's Carbon with indigo
as the colour of primary buttons in both modes, and as the interactive
colour of links and selected items in light mode, periwinkle in dark mode.
The keyboard focus is outlined in indigo in light mode and in white in dark
mode.

While something loads, grey placeholders in its shape stand in for it.
Panels and sheets slide or fade in as they open (the navigation, the folders
on small screens, the conversation, the user panel); with the system's
"reduce motion" setting they appear at once.

![Dark mode](../public/screenshots/mail-dark.png)

The UI is in German or English. Each user chooses the language and the
format of dates and numbers in their profile, on the **Display** tab. The
choice is stored on the server, so it follows you to other browsers and
devices.

- **Automatic (browser)**, the default, takes the language from the
  browser's preferences: German if German comes first, otherwise English.
- **Dates and numbers** offers German (Germany, Austria, Switzerland) and
  English (UK, Ireland, US) formats. Month and day names follow this setting
  too. On Automatic, it uses the browser's format for the chosen language,
  for example `de-AT` for an Austrian browser, and plain German or English
  when the browser has none.

The login page of a browser shows the settings of the last user who logged
in there. Error messages from the server are always in English.
