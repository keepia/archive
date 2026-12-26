# Tamper evidence

archivum can sign, every day, which messages the archive holds. If a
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
and signed with the attestation key set: Ed25519 and, since version
1.8.0, ML-DSA-65 as well, a post-quantum signature (see
[Post-quantum signatures](#post-quantum-signatures)). From that:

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

1. **Create the key set once** and copy the public keys off the host, for
   example into a password manager, on a printout, or to the auditor. Copy
   the whole `signing.pub`: it holds the Ed25519 key and its ML-DSA-65
   partner, and the Ed25519 block alone would count as an Ed25519-only key
   set:
   ```sh
   ./archivum attest keygen
   ./archivum attest public-key
   ```
   The web server writes an attestation every
   `ARCHIVUM_ATTEST_INTERVAL` (default 24h), the first one at its next
   start. `./archivum status` shows the newest one.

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
   dst=/srv/archivum-attest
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
   ./archivum attest check --file /offhost/latest/attestations.jsonl --public-key /offhost/signing.pub
   ```
   `--public-key` trusts only the keys given, not the ones on the host. The
   copy must be a prefix of the database chain: attestations that the copy
   has and the database lacks are findings. Without a database, for example
   on the machine with the copy, or an auditor's, with the `archivum`
   binary:
   ```sh
   archivum attest check --offline --file /srv/archivum-attest/latest/attestations.jsonl \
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
`chain` (a broken chain, a bad Ed25519 or ML-DSA-65 signature, an untrusted
key set, or an Ed25519-only attestation where a post-quantum one is required,
see [Post-quantum signatures](#post-quantum-signatures)) and `attest-stale`
(the newest attestation is older than twice `ARCHIVUM_ATTEST_INTERVAL`).
The [command reference](../reference/cli.md#verify) describes each finding.

Notes, which are no findings: the file lags behind the database (the next
attestation copies the entries), deletions not yet signed, a key change
(rotation), messages archived again after a restore or kept by another
message store when one store's copy was deleted (`re-archived`, naming the
row that holds the message now: first a copy the storage split made from
the attested row), which attestations the first post-quantum attestation
covers, and that the newest attestation has no post-quantum signature yet
although the key set has one (run `./archivum attest`).

## Post-quantum signatures

A key set created by `./archivum attest keygen` (version 1.8.0 or newer) has
two keys: Ed25519 and ML-DSA-65 (FIPS 204). Each attestation is then signed
with both, over the same text, which names both public keys (format 2). A
check accepts it only if both signatures are valid and the key set is
trusted, so a forger would have to break both. Format 2 lines are about
7.7 kB, a format 1 line about 0.6 kB: at the default interval that is about
2.8 MB a year in the file and as much in the database.

**Key sets.** `signing.pub` and `retired-keys.pem` hold PEM public keys. A
key set is an Ed25519 block, optionally followed directly by its ML-DSA-65
block; an Ed25519 block not followed by one is an Ed25519-only set (every key
from before 1.8.0). The same holds for the files given with `--public-key`
and for the keys in a [GoBD export](./gobd-export.md). An Ed25519 key with
an ML-DSA-65 partner never vouches alone: an attestation signed with that
Ed25519 key only is a `chain` finding, also from a retired set. A format 2
attestation must name the partner trusted with its Ed25519 key. Once a chain
has a format 2 attestation, every later one must be format 2 too. Without
any trusted key, the check learns the pairing from the chain itself and
reports an Ed25519 key that signs both ways.

**Upgrading an existing installation.** An Ed25519-only key keeps writing
format 1 attestations, byte for byte as before; `./archivum status`, `attest
public-key` and the web server's log say
`Ed25519 only; run ./archivum attest keygen --rotate for post-quantum signatures`.
To upgrade, after updating to 1.8.0 or newer:

```sh
./archivum attest keygen --rotate   # the Ed25519-only key moves to retired-keys.pem
./archivum attest                   # the first post-quantum attestation, now
```

Then copy the new `signing.pub` off the host, the whole file. The first
post-quantum attestation names the hash of the newest Ed25519-only one, and
through the chain of hashes its signatures cover every attestation before
it: `attest check` notes `attestations #1–#K-1 are covered by the
post-quantum signatures of #K (hash chain)`. Until you run `./archivum attest`,
`attest check` and `verify` note that the newest attestation has no
post-quantum signature. Old attestations stay valid as they are: the retired
Ed25519 key is still trusted for them. That is also the limit: whoever
breaks Ed25519 can still forge a chain or an export that contains no format
2 attestation, such as a copy that ends before #K. Keep an off-host copy of
the chain that includes #K and compare against it (`attest check --file`,
`export verify --attestations`).

A running web server needs no restart: it reads the key file for each
attestation, so its next one is signed with the new key set. Only the key
set in `signing.pub` signs; an attestation with a retired key, or an
Ed25519-only one after a post-quantum one, is refused, as it would break the
chain.

**Older versions.** Versions before 1.8.0 cannot check format 2: it
stops with `json: unknown field "format"` on the attestation file and
refuses a `signing.pub` or `retired-keys.pem` that holds an ML-DSA-65 key, so
it neither checks nor writes attestations there. It refuses instead of
skipping anything. Check format 2 attestations, also off the host and in an auditor's
copy of the binary, with 1.8.0 or newer. A version that meets a format
or algorithm it does not know says `... is not supported by this version of
archivum; update it` (up to 1.10: `keepia-archive`).

**A key set conflict.** `key sets conflict: Ed25519 key ... belongs to two
different key sets` (or the same for an ML-DSA-65 key) means that one key
is listed twice, once without its partner or with another one, across
`signing.pub`, `retired-keys.pem` or the `--public-key` files. A rotation
never does that: it writes the retired set's blocks in one write and always
creates fresh keys. Attestations and checks stop until the files agree;
nothing is lost. To resolve it, compare the files with your off-host copies
of `signing.pub`: there, the Ed25519 block that is directly followed by its
ML-DSA-65 block is the key set. Remove the other occurrence of that Ed25519
block (for example a `--public-key` file that holds only the first block of
`signing.pub`, or a set at the end of `retired-keys.pem` whose second block
is missing). Never settle it by removing the ML-DSA-65 block: that would make the
set Ed25519-only again, which accepts Ed25519-only signatures. If your
copies do not tell which pairing is right, treat the keys as possibly known
to others, keep the files as they are as evidence, and ask whoever holds
the copies before you change anything.

**A damaged key file.** `a damaged PEM block` means that a block in
`signing.pub`, `retired-keys.pem` or a `--public-key` file cannot be read.
Attestations and checks stop until it is repaired; nothing is lost. Replace
the file, or the block, from your off-host copy. If the damaged file is in the
`attest/` directory of an export, leave the export as it is and check it with
`--public-key` and your off-host copy of `signing.pub`: its own key files are
then not used as keys.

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
database. The web server at its start, `./archivum attest` and `./archivum backup` (with a
key) then import the missing attestations into the database. They check them
first (chain, trusted key, leaves file), move the message numbering past them,
and give new numbers to messages archived after the restore inside an imported
range. Run `./archivum attest` right after `./archivum migrate`, before anything archives.

`./archivum verify` then lists every attested message the restore lost as
`removed`. Those still on a server come back with the next sync. The others
are in the data directory as orphans: `./archivum verify --fix-orphans` moves them
to `data/orphans/<time>/`; copy that directory into `./import` and bring
them back with
`./archivum import NAME --from /import/<time> --format eml --folder restored`.
Either way they turn into `re-archived` notes.

If the file and the database disagree in any other way, nothing is written,
and `attest` and the web server log it; `verify` shows what differs.

## Key loss and rotation

For the operator. If the key is lost, or may be known to others:

```sh
./archivum attest keygen --rotate
```

The current key set, Ed25519-only or hybrid, moves to
`attest/retired-keys.pem`, where it stays trusted for older attestations,
and a new Ed25519 + ML-DSA-65 key set signs the next one. `verify` notes the
change. The web server keeps running and signs its next attestation with
the new key set. Run `./archivum attest` and copy the new `signing.pub` off the
host as well, the whole file. A check with `--public-key` then takes the old and the
new key sets (the copies of `signing.pub` from before and after, or
`retired-keys.pem` and the new `signing.pub`).

If the key file is gone while attestations exist, the web server logs an
error and writes none until you run `attest keygen --rotate`; it still
starts and archives.

To keep the key out of the data directory and its backups, point
`ARCHIVUM_ATTEST_KEY_FILE` at a separate mount. The attestation file,
the leaves and the public keys always stay in `data/attest/`.
