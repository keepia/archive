# Tamper evidence

keepia Archive can sign, every day, which messages the archive holds. If a
message disappears afterwards, `verify` names it, with the day it was
attested. This page explains what that proves, what it does not, and what
you and your operator have to do for it to be worth anything.

## Tamper-evident, not tamper-proof

The attestations do not stop anyone with access to PostgreSQL or the data
directory from deleting mail. They make a removal visible afterwards.

Someone who can change the database, the files **and** has the private key
can also rewrite the chain on the host. In the hosted instance that is the
operator, and anyone who takes over the host. The key lies in the data
directory, so every backup and every copy of it contains the key. The
evidence therefore never rests on the key staying secret, but on copies
kept somewhere the archive host cannot write: the public key and the
attestation file. Without those copies, the attestations only catch
mistakes and careless tampering. A user or auditor who holds such copies
can check them without the host; see step 3.

## What it proves, and what not

Each attestation covers the messages archived since the previous one, lists
their SHA-256 in a leaves file (the hash of the original bytes, also when
the file is stored encrypted), and is chained to the previous attestation
and signed with an Ed25519 key. From that:

- **Proven:** every message archived up to an attestation was in the archive
  at that time. A message removed or changed since then shows up in
  `verify` as `removed` (or `attestation`), with its hash and the
  attestation that covered it. A message inserted into an attested range
  afterwards shows up as `unattested`. Deletions recorded by the archive
  itself are signed with their hash, reason and time and are not findings.
  The reason is `retention` for a [deletion run](./retention.md) and
  `account_purge` for a message deleted with its
  [removed account](./accounts.md#deleting-a-removed-account-completely).
- **Not proven:** that every message reached the archive. IMAP accounts are
  snapshots, see [what each source guarantees](./accounts.md). Messages
  archived and removed between two attestations leave no trace. Locations,
  folders and flags are not covered, only message content.
- A database user can delete a message and insert a matching deletion record
  before the next attestation; the job then signs it as a deletion. It is
  not hidden: the deletion is in the signed chain with its hash, reason and
  time, and can be checked against the retention policy.

## What you do

The steps are the operator's; the public key and the copies of the
attestation file can be given to users or their auditors, who can check them
without the host (step 3).

1. **Create the key once** and copy the public key off the host, for
   example into a password manager, on a printout, or to the auditor:
   ```sh
   ./ka attest keygen
   ./ka attest public-key
   ```
   The web server writes an attestation every
   `KEEPIA_ARCHIVE_ATTEST_INTERVAL` (default 24h), the first one at its next
   start. `./ka status` shows the newest one.

2. **Copy the attestation file off the host, regularly**, to a place the
   archive host cannot write: another machine that pulls it, WORM storage,
   or an e-mail to an external mailbox. Keep dated copies rather than one
   that is overwritten: a host under someone else's control could otherwise
   hand over a shortened file. A daily pull from another machine, as root
   there because the files belong to the container user:
   ```sh
   #!/bin/sh
   # /usr/local/bin/pull-attestations, run daily by cron on another machine
   set -eu
   src=root@archive-host:/path/to/your/installation/data/attest
   dst=/srv/keepia-archive-attest
   day=$(date +%F)
   rsync -a --link-dest="$dst/latest" "$src/attestations.jsonl" "$src/signing.pub" "$src/leaves" "$dst/$day/"
   ln -sfn "$dst/$day" "$dst/latest"
   ```
   ```sh
   15 5 * * * /usr/local/bin/pull-attestations
   ```
   It copies the public file and the leaves, never `signing.key`.
   `--link-dest` makes unchanged files hard links, so each day costs only
   the new leaves file.

3. **Check against the copy**, from the archive host:
   ```sh
   ./ka attest check --file /offhost/latest/attestations.jsonl --public-key /offhost/signing.pub
   ```
   `--public-key` trusts only the keys given, not the ones on the host. The
   copy must be a prefix of the database chain: attestations that the copy
   has and the database lacks are findings. Without a database, for example
   on the machine with the copy, or an auditor's, with the `keepia-archive`
   binary:
   ```sh
   keepia-archive attest check --offline --file /srv/keepia-archive-attest/latest/attestations.jsonl \
     --public-key /safe/signing.pub
   ```
   This checks the chain, the signatures, every leaves file next to the file
   against its signed digest, and that each total follows from the previous
   one, so a message removed without a record shows up there too.

4. **Run `verify` weekly**, as in the [backup
   example](./operations.md#backups). It checks the attestations first and
   reports `attest-stale` when the newest one is older than twice the
   interval, so a job that stopped is noticed.

5. **Limit who has access** to PostgreSQL and the data directory, and keep
   backups where the archive host cannot change them.

## Findings

`verify` reports `removed` (an attested message is gone and no deletion was
recorded), `unattested` (a row inserted into an attested range afterwards),
`attestation` (an attestation no longer matches the database), `attest-file`
(the file or a leaves file differs from the database or does not parse),
`chain` (a broken chain, bad signature or untrusted key) and `attest-stale`
(the newest attestation is older than twice `KEEPIA_ARCHIVE_ATTEST_INTERVAL`).
The [command reference](../reference/cli.md#verify) describes each finding.

Notes, which are no findings: the file lags behind the database (the next
attestation copies the entries), deletions not yet signed, a key change
(rotation), and messages archived again after a restore (`re-archived`).

## GoBD

For archives kept under the German GoBD, the chain supports the unalterability
requirement as evidence: it documents when a message was in the archive and
makes a later removal visible. It is not a certification and does not replace
the procedure documentation (Verfahrensdokumentation), which should describe
the key, the off-host copies, who holds them and who checks them; see the
[template](./retention.md#procedure-documentation-verfahrensdokumentation).

A [GoBD export](./gobd-export.md) ties into the chain: before it reads, an
attestation is written if messages came since the newest one, and its
signed `STATEMENT.txt` names that attestation (seq and hash), signed with
the same key under its own header. The export holds that one entry, or the
whole chain with `--with-chain`; `export verify --attestations` compares it
with your off-host copy, and with the leaves files (in the export with
`--with-leaves`, or next to the copy) checks each exported message against
its attestation. The `attestation` column of `messages.csv` names the
attestation that covers each message.

## Restore from a backup

For the operator. A backup is the dump first, then the data directory, so after
a restore the attestation file in the data directory can be ahead of the
database. The web server at its start, `./ka attest` and `./ka backup` (with a
key) then import the missing attestations into the database. They check them
first (chain, trusted key, leaves file), move the message numbering past them,
and give new numbers to messages archived after the restore inside an imported
range. Run `./ka attest` right after `./ka migrate`, before anything archives.

`./ka verify` then lists every attested message the restore lost as
`removed`. Those still on a server come back with the next sync. The others
are in the data directory as orphans: `./ka verify --fix-orphans` moves them
to `data/orphans/<time>/`; copy that directory into `./import` and bring
them back with
`./ka import NAME --from /import/<time> --format eml --folder restored`.
Either way they turn into `re-archived` notes.

If the file and the database disagree in any other way, nothing is written,
and `attest` and the web server log it; `verify` shows what differs.

## Key loss and rotation

For the operator. If the key is lost, or may be known to others:

```sh
./ka attest keygen --rotate
```

The current public key moves to `attest/retired-keys.pem`, where it stays
trusted for older attestations, and a new key signs the next one. `verify`
notes the change. Copy the new `signing.pub` off the host as well. A check
with `--public-key` then takes the old and the new public key.

If the key file is gone while attestations exist, the web server logs an
error and writes none until you run `attest keygen --rotate`; it still
starts and archives.

To keep the key out of the data directory and its backups, point
`KEEPIA_ARCHIVE_ATTEST_KEY_FILE` at a separate mount. The attestation file,
the leaves and the public keys always stay in `data/attest/`.
