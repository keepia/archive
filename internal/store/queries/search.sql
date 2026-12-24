-- Listing and search for the web API. Results are ordered by date (newest
-- first) and paginated with a keyset cursor (sort_at, sha256).

-- name: SearchMessages :many
SELECT m.sha256, m.size, m.subject, m.from_addr, m.sent_at, m.sort_at, m.has_attachment,
       -- A sealed row (#22) shows subject, sender and preview from
       -- sealed_meta, opened in Go; its body_text is NULL. With a query,
       -- its snippet is made in Go from sealed_body (Headlines).
       -- no_summary (hold matching, which reads only sha256 and sort_at;
       -- pklnx/archivum#95) skips sealed_body, the snippet and text_match.
       -- Its zero value false keeps them.
       m.store_id, m.crypt_version, m.sealed_meta,
       (CASE WHEN sqlc.narg(query)::text IS NOT NULL AND NOT sqlc.arg(no_summary)::boolean AND m.crypt_version > 0 THEN m.sealed_body END)::bytea AS sealed_body,
       CASE
           WHEN sqlc.arg(no_summary)::boolean THEN ''
           WHEN sqlc.narg(query)::text IS NULL THEN left(coalesce(m.body_text, ''), 240)
           ELSE ts_headline('german', coalesce(m.body_text, ''),
                    websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                    websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                    websearch_to_tsquery('english', sqlc.narg(query)::text),
                    'MaxFragments=1, MaxWords=30, MinWords=12, StartSel=' || chr(57344) || ', StopSel=' || chr(57345))
       END::text AS snippet,
       -- The row is only in the archive: exactly the gone filter's predicate
       -- below, with its account scope, for this row. Each subquery looks
       -- up the row's locations through an index of message_locations (sha,
       -- or folder and sha), not a Seq Scan; OFFSET 0 keeps the planner from
       -- hashing all of the scope's locations up front.
       (EXISTS (
            SELECT 1 FROM message_locations g
            JOIN folders gf ON gf.id = g.folder_id
            JOIN accounts ga ON ga.id = gf.account_id
            WHERE g.message_sha256 = m.sha256 AND g.gone_at IS NOT NULL
              AND gf.account_id = ANY (sqlc.arg(accounts)::bigint[])
              AND (gf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(gf.account_id, gf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR gf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(g.id, gf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND ga.kind = 'imap'
            OFFSET 0)
        AND NOT EXISTS (
            SELECT 1 FROM message_locations p
            JOIN folders pf ON pf.id = p.folder_id
            JOIN accounts pa ON pa.id = pf.account_id
            WHERE p.message_sha256 = m.sha256 AND p.gone_at IS NULL
              AND pf.account_id = ANY (sqlc.arg(accounts)::bigint[])
              AND (pf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(pf.account_id, pf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR pf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(p.id, pf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND pa.kind = 'imap'
            OFFSET 0))::boolean AS gone,
       -- The message itself (subject, sender, body) matches the query, not
       -- only one of its attachments: exactly the query arm of the filters
       -- below without its attachment part. False rows get the snippet of
       -- their matching attachment (AttachmentSnippets).
       CASE WHEN sqlc.arg(no_summary)::boolean THEN true ELSE
       coalesce(sqlc.narg(query)::text IS NULL
                OR m.crypt_version = 0
                   AND m.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                                    websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                                    websearch_to_tsquery('english', sqlc.narg(query)::text))
                OR m.crypt_version = 0 AND m.subject ILIKE sqlc.narg(pattern)::text
                OR m.crypt_version = 0 AND m.from_addr ILIKE sqlc.narg(pattern)::text
                OR m.crypt_version > 0
                   AND m.tokens @@ sqlc.narg(query_tokens)::text::tsquery
                   AND m.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], m.crypt_key_id)]::tsquery
                OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(pattern_tokens)::text::tsquery, false) END::boolean AS text_match
FROM messages m
WHERE
  -- filters:begin (keep all copies equal; TestSearchFilterCopies checks)
  -- A plaintext row (crypt_version 0) is matched on its plaintext
  -- columns, a sealed row (#22) on its keyed tokens only: the empty search
  -- vector of a sealed row would match any negation.
  (sqlc.narg(query)::text IS NULL
   OR m.crypt_version = 0
      AND m.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                       websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                       websearch_to_tsquery('english', sqlc.narg(query)::text))
   OR m.crypt_version = 0 AND m.subject ILIKE sqlc.narg(pattern)::text
   OR m.crypt_version = 0 AND m.from_addr ILIKE sqlc.narg(pattern)::text
   -- The query's lexemes as tokens under the row's content key
   -- (query_key_tokens, one per key of token_keys); query_tokens joins
   -- them by OR, so that messages_tokens_idx finds the candidates.
   OR m.crypt_version > 0
      AND m.tokens @@ sqlc.narg(query_tokens)::text::tsquery
      AND m.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], m.crypt_key_id)]::tsquery
   -- The substring arm: every word of the query is a word or a word
   -- prefix of the subject, or every one of the sender.
   OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(pattern_tokens)::text::tsquery
   -- A match in the text of one attachment, found first by
   -- AttachmentMatches; with too many of them, att_walk checks the
   -- attachments of each message instead. All words must be in the
   -- message or all in one attachment.
   OR m.sha256 = ANY (sqlc.narg(att_shas)::bpchar[])
   OR sqlc.arg(att_walk)::boolean AND EXISTS (
       SELECT 1 FROM attachment_texts ax
       WHERE ax.message_sha256 = m.sha256
         -- Only rows with text: an empty one would match any negation. A
         -- sealed text (#22) has text only with status ok or truncated.
         AND (ax.crypt_version = 0 AND ax.body_text IS NOT NULL
              AND ax.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                                websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                                websearch_to_tsquery('english', sqlc.narg(query)::text))
              OR ax.crypt_version > 0 AND ax.status IN ('ok', 'truncated')
              AND ax.tokens @@ sqlc.narg(query_tokens)::text::tsquery
              AND ax.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], ax.crypt_key_id)]::tsquery)
         -- Only through a location of the scope that shows this copy's
         -- attachment text (attachment_text_ok, #539; per copy, #35), as
         -- AttachmentMatches checks for att_shas.
         AND EXISTS (
             SELECT 1 FROM message_locations al
             JOIN folders af ON af.id = al.folder_id
             WHERE al.message_sha256 = ax.message_sha256 AND al.store_id = ax.store_id AND al.attachment_text_ok
               AND af.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (af.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(af.account_id, af.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR af.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(al.id, af.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
             OFFSET 0)
       OFFSET 0))
  -- Only messages found in one of the scope's accounts (own or shared).
  -- An auditor's scope also names the folders (#393).
  AND EXISTS (
       SELECT 1 FROM message_locations l
       JOIN folders f ON f.id = l.folder_id
       WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id
         AND f.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (f.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(f.account_id, f.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR f.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(l.id, f.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
         AND (sqlc.narg(folder)::text IS NULL OR f.name = sqlc.narg(folder)::text))
  -- One row per message (#35): of the copies of a hash in several
  -- stores, the one with the lowest store id that has such a location.
  -- Store 0 is the lowest there is, so its rows need no lookup.
  AND (m.store_id = 0 OR NOT EXISTS (
       SELECT 1 FROM message_locations l
       JOIN folders f ON f.id = l.folder_id
       WHERE l.message_sha256 = m.sha256 AND l.store_id < m.store_id
         AND f.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (f.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(f.account_id, f.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR f.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(l.id, f.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
         AND (sqlc.narg(folder)::text IS NULL OR f.name = sqlc.narg(folder)::text)))
  -- Filters on single fields. Recipients and attachment names are only
  -- found here, not by the full-text query. A sealed row (#22) matches by
  -- the tokens of its words and word prefixes.
  AND (sqlc.narg(from_pattern)::text IS NULL
       OR m.crypt_version = 0 AND m.from_addr ILIKE sqlc.narg(from_pattern)::text
       OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(from_tokens)::text::tsquery)
  -- To or Cc of the message, or an envelope recipient (BCC included) of
  -- one of the viewer's own smtp locations. The envelope matches come as
  -- to_shas, found first by EnvelopeMatches, so that both arms use an
  -- index of messages. With too many of them, to_walk checks the envelopes
  -- of each message instead.
  AND (sqlc.narg(to_pattern)::text IS NULL
       OR m.crypt_version = 0 AND (coalesce(m.to_addr, '') || E'\n' || coalesce(m.cc_addr, '')) ILIKE sqlc.narg(to_pattern)::text
       OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(to_tokens)::text::tsquery
       OR m.sha256 = ANY (sqlc.narg(to_shas)::bpchar[])
       OR sqlc.arg(to_walk)::boolean AND EXISTS (
           SELECT 1 FROM message_locations rl
           JOIN envelopes re ON re.location_id = rl.id
           JOIN folders rf ON rf.id = rl.folder_id
           WHERE rl.message_sha256 = m.sha256
             AND rf.account_id = ANY (sqlc.arg(envelope_accounts)::bigint[])
             AND (re.crypt_version = 0 AND re.rcpt_text ILIKE sqlc.narg(to_pattern)::text
                  OR re.crypt_version > 0 AND re.rcpt_tokens @@ sqlc.narg(envelope_tokens)::text::tsquery)
           -- OFFSET 0 keeps the planner from hashing all matching envelopes
           -- up front: the check runs for each message of the walk.
           OFFSET 0))
  AND (sqlc.narg(attachment_pattern)::text IS NULL
       OR m.crypt_version = 0 AND m.attachment_names ILIKE sqlc.narg(attachment_pattern)::text
       OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(attachment_tokens)::text::tsquery)
  AND (NOT sqlc.arg(has_attachment)::boolean OR m.has_attachment)
  AND (sqlc.narg(thread)::text IS NULL OR COALESCE(m.thread_id, m.thread_tag, m.sha256) = sqlc.narg(thread)::text)
  AND (sqlc.narg(after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(after)::timestamptz)
  AND (sqlc.narg(before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(before)::timestamptz)
  -- Only in the archive: the scope's IMAP locations (narrowed to one
  -- account, if given) are all gone from the server. Import accounts say nothing about
  -- servers, and removed accounts are never reconciled, so they count as
  -- present. Starts from the few gone locations (message_locations_gone_idx).
  AND (NOT sqlc.arg(gone)::boolean OR m.sha256 IN (
       SELECT g.message_sha256 FROM message_locations g
       JOIN folders gf ON gf.id = g.folder_id
       JOIN accounts ga ON ga.id = gf.account_id
       WHERE g.gone_at IS NOT NULL
         AND gf.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (gf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(gf.account_id, gf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR gf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(g.id, gf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND ga.kind = 'imap'
         AND NOT EXISTS (
             SELECT 1 FROM message_locations p
             JOIN folders pf ON pf.id = p.folder_id
             JOIN accounts pa ON pa.id = pf.account_id
             WHERE p.message_sha256 = g.message_sha256 AND p.gone_at IS NULL
               AND pf.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (pf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(pf.account_id, pf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR pf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(p.id, pf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND pa.kind = 'imap')))
  -- filters:end
  -- Access by address (#128): with only address accounts in the scope,
  -- the visible hashes found first by AddressMatches. It only narrows;
  -- the location predicate still decides. Not among the filters: the
  -- newer-match check of SearchThreads leaves it out (a probe per row
  -- with every hash would cost more than the thread's few members).
  AND (NOT sqlc.arg(address_narrow)::boolean OR m.sha256 = ANY (sqlc.narg(address_shas)::bpchar[]))
  AND (sqlc.narg(cursor_at)::timestamptz IS NULL
       OR (m.sort_at, m.sha256) < (sqlc.narg(cursor_at)::timestamptz, sqlc.narg(cursor_sha)::text))
ORDER BY m.sort_at DESC, m.sha256 DESC
LIMIT sqlc.arg(row_limit);

-- name: SearchThreads :many
-- One row per thread (the thread key COALESCE(thread_id, thread_tag, sha256)): the
-- newest message of the thread that matches the filters. Walking the date
-- order and skipping messages with a newer match in their thread stops
-- after row_limit rows, like SearchMessages.
SELECT m.sha256, m.size, m.subject, m.from_addr, m.sent_at, m.sort_at, m.has_attachment,
       -- A sealed row (#22) shows subject, sender and preview from
       -- sealed_meta, opened in Go; its body_text is NULL. With a query,
       -- its snippet is made in Go from sealed_body (Headlines).
       -- no_summary (hold matching, which reads only sha256 and sort_at;
       -- pklnx/archivum#95) skips sealed_body, the snippet and text_match.
       -- Its zero value false keeps them.
       m.store_id, m.crypt_version, m.sealed_meta,
       (CASE WHEN sqlc.narg(query)::text IS NOT NULL AND NOT sqlc.arg(no_summary)::boolean AND m.crypt_version > 0 THEN m.sealed_body END)::bytea AS sealed_body,
       CASE
           WHEN sqlc.arg(no_summary)::boolean THEN ''
           WHEN sqlc.narg(query)::text IS NULL THEN left(coalesce(m.body_text, ''), 240)
           ELSE ts_headline('german', coalesce(m.body_text, ''),
                    websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                    websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                    websearch_to_tsquery('english', sqlc.narg(query)::text),
                    'MaxFragments=1, MaxWords=30, MinWords=12, StartSel=' || chr(57344) || ', StopSel=' || chr(57345))
       END::text AS snippet,
       -- The row is only in the archive: exactly the gone filter's predicate
       -- below, with its account scope, for this row. Each subquery looks
       -- up the row's locations through an index of message_locations (sha,
       -- or folder and sha), not a Seq Scan; OFFSET 0 keeps the planner from
       -- hashing all of the scope's locations up front.
       (EXISTS (
            SELECT 1 FROM message_locations g
            JOIN folders gf ON gf.id = g.folder_id
            JOIN accounts ga ON ga.id = gf.account_id
            WHERE g.message_sha256 = m.sha256 AND g.gone_at IS NOT NULL
              AND gf.account_id = ANY (sqlc.arg(accounts)::bigint[])
              AND (gf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(gf.account_id, gf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR gf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(g.id, gf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND ga.kind = 'imap'
            OFFSET 0)
        AND NOT EXISTS (
            SELECT 1 FROM message_locations p
            JOIN folders pf ON pf.id = p.folder_id
            JOIN accounts pa ON pa.id = pf.account_id
            WHERE p.message_sha256 = m.sha256 AND p.gone_at IS NULL
              AND pf.account_id = ANY (sqlc.arg(accounts)::bigint[])
              AND (pf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(pf.account_id, pf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR pf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(p.id, pf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND pa.kind = 'imap'
            OFFSET 0))::boolean AS gone,
       -- The message itself (subject, sender, body) matches the query, not
       -- only one of its attachments: exactly the query arm of the filters
       -- below without its attachment part. False rows get the snippet of
       -- their matching attachment (AttachmentSnippets).
       CASE WHEN sqlc.arg(no_summary)::boolean THEN true ELSE
       coalesce(sqlc.narg(query)::text IS NULL
                OR m.crypt_version = 0
                   AND m.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                                    websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                                    websearch_to_tsquery('english', sqlc.narg(query)::text))
                OR m.crypt_version = 0 AND m.subject ILIKE sqlc.narg(pattern)::text
                OR m.crypt_version = 0 AND m.from_addr ILIKE sqlc.narg(pattern)::text
                OR m.crypt_version > 0
                   AND m.tokens @@ sqlc.narg(query_tokens)::text::tsquery
                   AND m.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], m.crypt_key_id)]::tsquery
                OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(pattern_tokens)::text::tsquery, false) END::boolean AS text_match,
       COALESCE(m.thread_id, m.thread_tag, m.sha256)::text AS thread_key
FROM messages m
WHERE
  -- filters:begin (keep all copies equal; TestSearchFilterCopies checks)
  -- A plaintext row (crypt_version 0) is matched on its plaintext
  -- columns, a sealed row (#22) on its keyed tokens only: the empty search
  -- vector of a sealed row would match any negation.
  (sqlc.narg(query)::text IS NULL
   OR m.crypt_version = 0
      AND m.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                       websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                       websearch_to_tsquery('english', sqlc.narg(query)::text))
   OR m.crypt_version = 0 AND m.subject ILIKE sqlc.narg(pattern)::text
   OR m.crypt_version = 0 AND m.from_addr ILIKE sqlc.narg(pattern)::text
   -- The query's lexemes as tokens under the row's content key
   -- (query_key_tokens, one per key of token_keys); query_tokens joins
   -- them by OR, so that messages_tokens_idx finds the candidates.
   OR m.crypt_version > 0
      AND m.tokens @@ sqlc.narg(query_tokens)::text::tsquery
      AND m.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], m.crypt_key_id)]::tsquery
   -- The substring arm: every word of the query is a word or a word
   -- prefix of the subject, or every one of the sender.
   OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(pattern_tokens)::text::tsquery
   -- A match in the text of one attachment, found first by
   -- AttachmentMatches; with too many of them, att_walk checks the
   -- attachments of each message instead. All words must be in the
   -- message or all in one attachment.
   OR m.sha256 = ANY (sqlc.narg(att_shas)::bpchar[])
   OR sqlc.arg(att_walk)::boolean AND EXISTS (
       SELECT 1 FROM attachment_texts ax
       WHERE ax.message_sha256 = m.sha256
         -- Only rows with text: an empty one would match any negation. A
         -- sealed text (#22) has text only with status ok or truncated.
         AND (ax.crypt_version = 0 AND ax.body_text IS NOT NULL
              AND ax.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                                websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                                websearch_to_tsquery('english', sqlc.narg(query)::text))
              OR ax.crypt_version > 0 AND ax.status IN ('ok', 'truncated')
              AND ax.tokens @@ sqlc.narg(query_tokens)::text::tsquery
              AND ax.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], ax.crypt_key_id)]::tsquery)
         -- Only through a location of the scope that shows this copy's
         -- attachment text (attachment_text_ok, #539; per copy, #35), as
         -- AttachmentMatches checks for att_shas.
         AND EXISTS (
             SELECT 1 FROM message_locations al
             JOIN folders af ON af.id = al.folder_id
             WHERE al.message_sha256 = ax.message_sha256 AND al.store_id = ax.store_id AND al.attachment_text_ok
               AND af.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (af.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(af.account_id, af.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR af.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(al.id, af.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
             OFFSET 0)
       OFFSET 0))
  -- Only messages found in one of the scope's accounts (own or shared).
  -- An auditor's scope also names the folders (#393).
  AND EXISTS (
       SELECT 1 FROM message_locations l
       JOIN folders f ON f.id = l.folder_id
       WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id
         AND f.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (f.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(f.account_id, f.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR f.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(l.id, f.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
         AND (sqlc.narg(folder)::text IS NULL OR f.name = sqlc.narg(folder)::text))
  -- One row per message (#35): of the copies of a hash in several
  -- stores, the one with the lowest store id that has such a location.
  -- Store 0 is the lowest there is, so its rows need no lookup.
  AND (m.store_id = 0 OR NOT EXISTS (
       SELECT 1 FROM message_locations l
       JOIN folders f ON f.id = l.folder_id
       WHERE l.message_sha256 = m.sha256 AND l.store_id < m.store_id
         AND f.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (f.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(f.account_id, f.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR f.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(l.id, f.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
         AND (sqlc.narg(folder)::text IS NULL OR f.name = sqlc.narg(folder)::text)))
  -- Filters on single fields. Recipients and attachment names are only
  -- found here, not by the full-text query. A sealed row (#22) matches by
  -- the tokens of its words and word prefixes.
  AND (sqlc.narg(from_pattern)::text IS NULL
       OR m.crypt_version = 0 AND m.from_addr ILIKE sqlc.narg(from_pattern)::text
       OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(from_tokens)::text::tsquery)
  -- To or Cc of the message, or an envelope recipient (BCC included) of
  -- one of the viewer's own smtp locations. The envelope matches come as
  -- to_shas, found first by EnvelopeMatches, so that both arms use an
  -- index of messages. With too many of them, to_walk checks the envelopes
  -- of each message instead.
  AND (sqlc.narg(to_pattern)::text IS NULL
       OR m.crypt_version = 0 AND (coalesce(m.to_addr, '') || E'\n' || coalesce(m.cc_addr, '')) ILIKE sqlc.narg(to_pattern)::text
       OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(to_tokens)::text::tsquery
       OR m.sha256 = ANY (sqlc.narg(to_shas)::bpchar[])
       OR sqlc.arg(to_walk)::boolean AND EXISTS (
           SELECT 1 FROM message_locations rl
           JOIN envelopes re ON re.location_id = rl.id
           JOIN folders rf ON rf.id = rl.folder_id
           WHERE rl.message_sha256 = m.sha256
             AND rf.account_id = ANY (sqlc.arg(envelope_accounts)::bigint[])
             AND (re.crypt_version = 0 AND re.rcpt_text ILIKE sqlc.narg(to_pattern)::text
                  OR re.crypt_version > 0 AND re.rcpt_tokens @@ sqlc.narg(envelope_tokens)::text::tsquery)
           -- OFFSET 0 keeps the planner from hashing all matching envelopes
           -- up front: the check runs for each message of the walk.
           OFFSET 0))
  AND (sqlc.narg(attachment_pattern)::text IS NULL
       OR m.crypt_version = 0 AND m.attachment_names ILIKE sqlc.narg(attachment_pattern)::text
       OR m.crypt_version > 0 AND m.tokens @@ sqlc.narg(attachment_tokens)::text::tsquery)
  AND (NOT sqlc.arg(has_attachment)::boolean OR m.has_attachment)
  AND (sqlc.narg(thread)::text IS NULL OR COALESCE(m.thread_id, m.thread_tag, m.sha256) = sqlc.narg(thread)::text)
  AND (sqlc.narg(after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(after)::timestamptz)
  AND (sqlc.narg(before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(before)::timestamptz)
  -- Only in the archive: the scope's IMAP locations (narrowed to one
  -- account, if given) are all gone from the server. Import accounts say nothing about
  -- servers, and removed accounts are never reconciled, so they count as
  -- present. Starts from the few gone locations (message_locations_gone_idx).
  AND (NOT sqlc.arg(gone)::boolean OR m.sha256 IN (
       SELECT g.message_sha256 FROM message_locations g
       JOIN folders gf ON gf.id = g.folder_id
       JOIN accounts ga ON ga.id = gf.account_id
       WHERE g.gone_at IS NOT NULL
         AND gf.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (gf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(gf.account_id, gf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR gf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(g.id, gf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND ga.kind = 'imap'
         AND NOT EXISTS (
             SELECT 1 FROM message_locations p
             JOIN folders pf ON pf.id = p.folder_id
             JOIN accounts pa ON pa.id = pf.account_id
             WHERE p.message_sha256 = g.message_sha256 AND p.gone_at IS NULL
               AND pf.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (pf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(pf.account_id, pf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR pf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(p.id, pf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND pa.kind = 'imap')))
  -- filters:end
  -- Access by address (#128): with only address accounts in the scope,
  -- the visible hashes found first by AddressMatches. It only narrows;
  -- the location predicate still decides. Not among the filters: the
  -- newer-match check of SearchThreads leaves it out (a probe per row
  -- with every hash would cost more than the thread's few members).
  AND (NOT sqlc.arg(address_narrow)::boolean OR m.sha256 = ANY (sqlc.narg(address_shas)::bpchar[]))
  AND NOT EXISTS (
      SELECT 1 FROM messages n
      WHERE COALESCE(n.thread_id, n.thread_tag, n.sha256) = COALESCE(m.thread_id, m.thread_tag, m.sha256)
        AND (n.sort_at, n.sha256) > (m.sort_at, m.sha256)
        AND
        -- filters:begin (keep all copies equal; TestSearchFilterCopies checks)
        -- A plaintext row (crypt_version 0) is matched on its plaintext
        -- columns, a sealed row (#22) on its keyed tokens only: the empty search
        -- vector of a sealed row would match any negation.
        (sqlc.narg(query)::text IS NULL
         OR n.crypt_version = 0
            AND n.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                             websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                             websearch_to_tsquery('english', sqlc.narg(query)::text))
         OR n.crypt_version = 0 AND n.subject ILIKE sqlc.narg(pattern)::text
         OR n.crypt_version = 0 AND n.from_addr ILIKE sqlc.narg(pattern)::text
         -- The query's lexemes as tokens under the row's content key
         -- (query_key_tokens, one per key of token_keys); query_tokens joins
         -- them by OR, so that messages_tokens_idx finds the candidates.
         OR n.crypt_version > 0
            AND n.tokens @@ sqlc.narg(query_tokens)::text::tsquery
            AND n.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], n.crypt_key_id)]::tsquery
         -- The substring arm: every word of the query is a word or a word
         -- prefix of the subject, or every one of the sender.
         OR n.crypt_version > 0 AND n.tokens @@ sqlc.narg(pattern_tokens)::text::tsquery
         -- A match in the text of one attachment, found first by
         -- AttachmentMatches; with too many of them, att_walk checks the
         -- attachments of each message instead. All words must be in the
         -- message or all in one attachment.
         OR n.sha256 = ANY (sqlc.narg(att_shas)::bpchar[])
         OR sqlc.arg(att_walk)::boolean AND EXISTS (
             SELECT 1 FROM attachment_texts ax
             WHERE ax.message_sha256 = n.sha256
               -- Only rows with text: an empty one would match any negation. A
               -- sealed text (#22) has text only with status ok or truncated.
               AND (ax.crypt_version = 0 AND ax.body_text IS NOT NULL
                    AND ax.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                                      websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                                      websearch_to_tsquery('english', sqlc.narg(query)::text))
                    OR ax.crypt_version > 0 AND ax.status IN ('ok', 'truncated')
                    AND ax.tokens @@ sqlc.narg(query_tokens)::text::tsquery
                    AND ax.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], ax.crypt_key_id)]::tsquery)
               -- Only through a location of the scope that shows this copy's
               -- attachment text (attachment_text_ok, #539; per copy, #35), as
               -- AttachmentMatches checks for att_shas.
               AND EXISTS (
                   SELECT 1 FROM message_locations al
                   JOIN folders af ON af.id = al.folder_id
                   WHERE al.message_sha256 = ax.message_sha256 AND al.store_id = ax.store_id AND al.attachment_text_ok
                     AND af.account_id = ANY (sqlc.arg(accounts)::bigint[])
                     AND (af.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(af.account_id, af.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR af.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(al.id, af.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
                   OFFSET 0)
             OFFSET 0))
        -- Only messages found in one of the scope's accounts (own or shared).
        -- An auditor's scope also names the folders (#393).
        AND EXISTS (
             SELECT 1 FROM message_locations l
             JOIN folders f ON f.id = l.folder_id
             WHERE l.message_sha256 = n.sha256 AND l.store_id = n.store_id
               AND f.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (f.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(f.account_id, f.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR f.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(l.id, f.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
               AND (sqlc.narg(folder)::text IS NULL OR f.name = sqlc.narg(folder)::text))
        -- One row per message (#35): of the copies of a hash in several
        -- stores, the one with the lowest store id that has such a location.
        -- Store 0 is the lowest there is, so its rows need no lookup.
        AND (n.store_id = 0 OR NOT EXISTS (
             SELECT 1 FROM message_locations l
             JOIN folders f ON f.id = l.folder_id
             WHERE l.message_sha256 = n.sha256 AND l.store_id < n.store_id
               AND f.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (f.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(f.account_id, f.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR f.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(l.id, f.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
               AND (sqlc.narg(folder)::text IS NULL OR f.name = sqlc.narg(folder)::text)))
        -- Filters on single fields. Recipients and attachment names are only
        -- found here, not by the full-text query. A sealed row (#22) matches by
        -- the tokens of its words and word prefixes.
        AND (sqlc.narg(from_pattern)::text IS NULL
             OR n.crypt_version = 0 AND n.from_addr ILIKE sqlc.narg(from_pattern)::text
             OR n.crypt_version > 0 AND n.tokens @@ sqlc.narg(from_tokens)::text::tsquery)
        -- To or Cc of the message, or an envelope recipient (BCC included) of
        -- one of the viewer's own smtp locations. The envelope matches come as
        -- to_shas, found first by EnvelopeMatches, so that both arms use an
        -- index of messages. With too many of them, to_walk checks the envelopes
        -- of each message instead.
        AND (sqlc.narg(to_pattern)::text IS NULL
             OR n.crypt_version = 0 AND (coalesce(n.to_addr, '') || E'\n' || coalesce(n.cc_addr, '')) ILIKE sqlc.narg(to_pattern)::text
             OR n.crypt_version > 0 AND n.tokens @@ sqlc.narg(to_tokens)::text::tsquery
             OR n.sha256 = ANY (sqlc.narg(to_shas)::bpchar[])
             OR sqlc.arg(to_walk)::boolean AND EXISTS (
                 SELECT 1 FROM message_locations rl
                 JOIN envelopes re ON re.location_id = rl.id
                 JOIN folders rf ON rf.id = rl.folder_id
                 WHERE rl.message_sha256 = n.sha256
                   AND rf.account_id = ANY (sqlc.arg(envelope_accounts)::bigint[])
                   AND (re.crypt_version = 0 AND re.rcpt_text ILIKE sqlc.narg(to_pattern)::text
                        OR re.crypt_version > 0 AND re.rcpt_tokens @@ sqlc.narg(envelope_tokens)::text::tsquery)
                 -- OFFSET 0 keeps the planner from hashing all matching envelopes
                 -- up front: the check runs for each message of the walk.
                 OFFSET 0))
        AND (sqlc.narg(attachment_pattern)::text IS NULL
             OR n.crypt_version = 0 AND n.attachment_names ILIKE sqlc.narg(attachment_pattern)::text
             OR n.crypt_version > 0 AND n.tokens @@ sqlc.narg(attachment_tokens)::text::tsquery)
        AND (NOT sqlc.arg(has_attachment)::boolean OR n.has_attachment)
        AND (sqlc.narg(thread)::text IS NULL OR COALESCE(n.thread_id, n.thread_tag, n.sha256) = sqlc.narg(thread)::text)
        AND (sqlc.narg(after)::timestamptz IS NULL OR n.sort_at >= sqlc.narg(after)::timestamptz)
        AND (sqlc.narg(before)::timestamptz IS NULL OR n.sort_at < sqlc.narg(before)::timestamptz)
        -- Only in the archive: the scope's IMAP locations (narrowed to one
        -- account, if given) are all gone from the server. Import accounts say nothing about
        -- servers, and removed accounts are never reconciled, so they count as
        -- present. Starts from the few gone locations (message_locations_gone_idx).
        AND (NOT sqlc.arg(gone)::boolean OR n.sha256 IN (
             SELECT g.message_sha256 FROM message_locations g
             JOIN folders gf ON gf.id = g.folder_id
             JOIN accounts ga ON ga.id = gf.account_id
             WHERE g.gone_at IS NOT NULL
               AND gf.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (gf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(gf.account_id, gf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR gf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(g.id, gf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND ga.kind = 'imap'
               AND NOT EXISTS (
                   SELECT 1 FROM message_locations p
                   JOIN folders pf ON pf.id = p.folder_id
                   JOIN accounts pa ON pa.id = pf.account_id
                   WHERE p.message_sha256 = g.message_sha256 AND p.gone_at IS NULL
                     AND pf.account_id = ANY (sqlc.arg(accounts)::bigint[])
                     AND (pf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(pf.account_id, pf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR pf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(p.id, pf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND pa.kind = 'imap')))
        -- filters:end
  )
  AND (sqlc.narg(cursor_at)::timestamptz IS NULL
       OR (m.sort_at, m.sha256) < (sqlc.narg(cursor_at)::timestamptz, sqlc.narg(cursor_sha)::text))
ORDER BY m.sort_at DESC, m.sha256 DESC
LIMIT sqlc.arg(row_limit);

-- name: CountThreadMatches :many
-- The number of messages per thread that match the filters, for the rows
-- of one SearchThreads page.
SELECT COALESCE(t.thread_id, t.thread_tag, t.sha256)::text AS thread_key, count(*)::bigint AS matches
FROM messages t
WHERE COALESCE(t.thread_id, t.thread_tag, t.sha256) = ANY(sqlc.arg(thread_keys)::text[])
  AND
  -- filters:begin (keep all copies equal; TestSearchFilterCopies checks)
  -- A plaintext row (crypt_version 0) is matched on its plaintext
  -- columns, a sealed row (#22) on its keyed tokens only: the empty search
  -- vector of a sealed row would match any negation.
  (sqlc.narg(query)::text IS NULL
   OR t.crypt_version = 0
      AND t.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                       websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                       websearch_to_tsquery('english', sqlc.narg(query)::text))
   OR t.crypt_version = 0 AND t.subject ILIKE sqlc.narg(pattern)::text
   OR t.crypt_version = 0 AND t.from_addr ILIKE sqlc.narg(pattern)::text
   -- The query's lexemes as tokens under the row's content key
   -- (query_key_tokens, one per key of token_keys); query_tokens joins
   -- them by OR, so that messages_tokens_idx finds the candidates.
   OR t.crypt_version > 0
      AND t.tokens @@ sqlc.narg(query_tokens)::text::tsquery
      AND t.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], t.crypt_key_id)]::tsquery
   -- The substring arm: every word of the query is a word or a word
   -- prefix of the subject, or every one of the sender.
   OR t.crypt_version > 0 AND t.tokens @@ sqlc.narg(pattern_tokens)::text::tsquery
   -- A match in the text of one attachment, found first by
   -- AttachmentMatches; with too many of them, att_walk checks the
   -- attachments of each message instead. All words must be in the
   -- message or all in one attachment.
   OR t.sha256 = ANY (sqlc.narg(att_shas)::bpchar[])
   OR sqlc.arg(att_walk)::boolean AND EXISTS (
       SELECT 1 FROM attachment_texts ax
       WHERE ax.message_sha256 = t.sha256
         -- Only rows with text: an empty one would match any negation. A
         -- sealed text (#22) has text only with status ok or truncated.
         AND (ax.crypt_version = 0 AND ax.body_text IS NOT NULL
              AND ax.search @@ (websearch_to_tsquery('simple', sqlc.narg(query)::text) ||
                                websearch_to_tsquery('german', sqlc.narg(query)::text) ||
                                websearch_to_tsquery('english', sqlc.narg(query)::text))
              OR ax.crypt_version > 0 AND ax.status IN ('ok', 'truncated')
              AND ax.tokens @@ sqlc.narg(query_tokens)::text::tsquery
              AND ax.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], ax.crypt_key_id)]::tsquery)
         -- Only through a location of the scope that shows this copy's
         -- attachment text (attachment_text_ok, #539; per copy, #35), as
         -- AttachmentMatches checks for att_shas.
         AND EXISTS (
             SELECT 1 FROM message_locations al
             JOIN folders af ON af.id = al.folder_id
             WHERE al.message_sha256 = ax.message_sha256 AND al.store_id = ax.store_id AND al.attachment_text_ok
               AND af.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (af.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(af.account_id, af.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR af.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(al.id, af.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
             OFFSET 0)
       OFFSET 0))
  -- Only messages found in one of the scope's accounts (own or shared).
  -- An auditor's scope also names the folders (#393).
  AND EXISTS (
       SELECT 1 FROM message_locations l
       JOIN folders f ON f.id = l.folder_id
       WHERE l.message_sha256 = t.sha256 AND l.store_id = t.store_id
         AND f.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (f.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(f.account_id, f.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR f.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(l.id, f.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
         AND (sqlc.narg(folder)::text IS NULL OR f.name = sqlc.narg(folder)::text))
  -- One row per message (#35): of the copies of a hash in several
  -- stores, the one with the lowest store id that has such a location.
  -- Store 0 is the lowest there is, so its rows need no lookup.
  AND (t.store_id = 0 OR NOT EXISTS (
       SELECT 1 FROM message_locations l
       JOIN folders f ON f.id = l.folder_id
       WHERE l.message_sha256 = t.sha256 AND l.store_id < t.store_id
         AND f.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (f.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(f.account_id, f.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR f.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(l.id, f.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[]))
         AND (sqlc.narg(folder)::text IS NULL OR f.name = sqlc.narg(folder)::text)))
  -- Filters on single fields. Recipients and attachment names are only
  -- found here, not by the full-text query. A sealed row (#22) matches by
  -- the tokens of its words and word prefixes.
  AND (sqlc.narg(from_pattern)::text IS NULL
       OR t.crypt_version = 0 AND t.from_addr ILIKE sqlc.narg(from_pattern)::text
       OR t.crypt_version > 0 AND t.tokens @@ sqlc.narg(from_tokens)::text::tsquery)
  -- To or Cc of the message, or an envelope recipient (BCC included) of
  -- one of the viewer's own smtp locations. The envelope matches come as
  -- to_shas, found first by EnvelopeMatches, so that both arms use an
  -- index of messages. With too many of them, to_walk checks the envelopes
  -- of each message instead.
  AND (sqlc.narg(to_pattern)::text IS NULL
       OR t.crypt_version = 0 AND (coalesce(t.to_addr, '') || E'\n' || coalesce(t.cc_addr, '')) ILIKE sqlc.narg(to_pattern)::text
       OR t.crypt_version > 0 AND t.tokens @@ sqlc.narg(to_tokens)::text::tsquery
       OR t.sha256 = ANY (sqlc.narg(to_shas)::bpchar[])
       OR sqlc.arg(to_walk)::boolean AND EXISTS (
           SELECT 1 FROM message_locations rl
           JOIN envelopes re ON re.location_id = rl.id
           JOIN folders rf ON rf.id = rl.folder_id
           WHERE rl.message_sha256 = t.sha256
             AND rf.account_id = ANY (sqlc.arg(envelope_accounts)::bigint[])
             AND (re.crypt_version = 0 AND re.rcpt_text ILIKE sqlc.narg(to_pattern)::text
                  OR re.crypt_version > 0 AND re.rcpt_tokens @@ sqlc.narg(envelope_tokens)::text::tsquery)
           -- OFFSET 0 keeps the planner from hashing all matching envelopes
           -- up front: the check runs for each message of the walk.
           OFFSET 0))
  AND (sqlc.narg(attachment_pattern)::text IS NULL
       OR t.crypt_version = 0 AND t.attachment_names ILIKE sqlc.narg(attachment_pattern)::text
       OR t.crypt_version > 0 AND t.tokens @@ sqlc.narg(attachment_tokens)::text::tsquery)
  AND (NOT sqlc.arg(has_attachment)::boolean OR t.has_attachment)
  AND (sqlc.narg(thread)::text IS NULL OR COALESCE(t.thread_id, t.thread_tag, t.sha256) = sqlc.narg(thread)::text)
  AND (sqlc.narg(after)::timestamptz IS NULL OR t.sort_at >= sqlc.narg(after)::timestamptz)
  AND (sqlc.narg(before)::timestamptz IS NULL OR t.sort_at < sqlc.narg(before)::timestamptz)
  -- Only in the archive: the scope's IMAP locations (narrowed to one
  -- account, if given) are all gone from the server. Import accounts say nothing about
  -- servers, and removed accounts are never reconciled, so they count as
  -- present. Starts from the few gone locations (message_locations_gone_idx).
  AND (NOT sqlc.arg(gone)::boolean OR t.sha256 IN (
       SELECT g.message_sha256 FROM message_locations g
       JOIN folders gf ON gf.id = g.folder_id
       JOIN accounts ga ON ga.id = gf.account_id
       WHERE g.gone_at IS NOT NULL
         AND gf.account_id = ANY (sqlc.arg(accounts)::bigint[])
         AND (gf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(gf.account_id, gf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR gf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(g.id, gf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND ga.kind = 'imap'
         AND NOT EXISTS (
             SELECT 1 FROM message_locations p
             JOIN folders pf ON pf.id = p.folder_id
             JOIN accounts pa ON pa.id = pf.account_id
             WHERE p.message_sha256 = g.message_sha256 AND p.gone_at IS NULL
               AND pf.account_id = ANY (sqlc.arg(accounts)::bigint[])
               AND (pf.account_id = ANY (sqlc.arg(scope_all_folder_accounts)::bigint[]) OR scope_folder_granted(pf.account_id, pf.id, sqlc.arg(scope_folder_accounts)::bigint[], sqlc.arg(scope_folders)::bigint[]) OR pf.account_id = ANY (sqlc.arg(scope_address_accounts)::bigint[]) AND scope_address_granted(p.id, pf.account_id, sqlc.arg(scope_address_accounts)::bigint[], sqlc.arg(scope_address_keys)::text[], sqlc.arg(scope_address_from)::timestamptz[], sqlc.arg(scope_address_until)::timestamptz[])) AND pa.kind = 'imap')))
  -- filters:end
  -- Access by address (#128): with only address accounts in the scope,
  -- the visible hashes found first by AddressMatches. It only narrows;
  -- the location predicate still decides. Not among the filters: the
  -- newer-match check of SearchThreads leaves it out (a probe per row
  -- with every hash would cost more than the thread's few members).
  AND (NOT sqlc.arg(address_narrow)::boolean OR t.sha256 = ANY (sqlc.narg(address_shas)::bpchar[]))
GROUP BY 1;

-- name: LocalHashLookup :exec
-- For the rest of the transaction, the plans of the lookups by hash
-- (GetMessageSummary, ListLocations, OfflineFiles, VisibleHashes), of
-- ListConversation and of HashIsThreadID: without sorts only
-- message_locations_folder_sha_idx gives OfflineFiles and VisibleHashes the
-- order they ask for, without sequential scans no table is read in full
-- while it has no statistics, and no JIT compilation, which the estimate
-- for many folders would start. These queries run only in a transaction
-- that has run this (in Go: hashLookup, OfflineFiles, visibleSnapshot): a
-- cached plan keeps the settings it was made with.
SELECT set_config('jit', 'off', true), set_config('enable_seqscan', 'off', true),
       set_config('enable_sort', 'off', true), set_config('enable_incremental_sort', 'off', true);

-- name: HashIsThreadID :one
-- Whether a message has key, a text in the form of a message hash, as its
-- thread ID (threadEmpty in Go, pklnx/archivum#262). A thread ID is the
-- first reference, else In-Reply-To, else the Message-ID, each in its
-- own column of the same row, so the row is found through their indexes.
-- Not through messages_thread_idx: it holds the hashes of messages without
-- an ID too. A sealed row needs no check: its thread key is a tag, which
-- never has the length of a hash. Runs after LocalHashLookup.
SELECT EXISTS (SELECT 1 FROM messages m
               WHERE m.thread_id = @key::text
                 AND (m.message_id = @key::text OR m.in_reply_to = @key::text
                      OR m.reference_ids @> ARRAY[@key::text]));

-- name: GetMessageSummary :one
-- Only if the message was found in one of the scope's accounts, in a
-- folder and the period of the scope (#393). Of the copies of the hash in
-- several stores (#35), the one with the lowest store id that has such a
-- location: its file is the one the message routes serve.
--
-- Starts from the scope's folders (p) and looks for the hash in each,
-- through message_locations_folder_sha_idx, so that the work depends only
-- on these folders (pklnx/archivum#262). p only leaves out folders that are
-- not granted; the scope predicate still decides. The hash is compared as
-- a range, and with the value from unnest, never with the parameter: with
-- "=", or with a value the planner knows, it can take the index over the
-- hash alone and read the locations of all accounts. The message rows are
-- then read by primary key. Runs after LocalHashLookup.
SELECT m.sha256, m.store_id, m.size, m.message_id, m.subject, m.from_addr, m.sent_at, m.sort_at, m.stored_path,
       m.in_reply_to, m.thread_id, COALESCE(m.thread_id, m.thread_tag, m.sha256)::text AS thread_key,
       -- A sealed row (#22): its content is in sealed_meta, opened in Go.
       m.crypt_version, m.sealed_meta
FROM (
    SELECT DISTINCT s.sha, l.store_id
    FROM unnest(ARRAY[@sha256::bpchar]) AS s (sha)
    CROSS JOIN LATERAL (
        SELECT pf.id FROM folders pf
        WHERE pf.account_id = ANY (@accounts::bigint[])
          AND (pf.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR pf.id = ANY (@scope_folders::bigint[]) OR pf.account_id = ANY (@scope_address_accounts::bigint[]))
        OFFSET 0) p
    CROSS JOIN LATERAL (
        SELECT pl.id, pl.folder_id, pl.store_id FROM message_locations pl
        WHERE pl.folder_id = p.id AND pl.message_sha256 >= s.sha AND pl.message_sha256 <= s.sha
        OFFSET 0) l
    JOIN folders f ON f.id = l.folder_id
    WHERE f.account_id = ANY (@accounts::bigint[])
      AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))
    OFFSET 0) c
CROSS JOIN LATERAL (
    SELECT mm.sha256, mm.store_id, mm.size, mm.message_id, mm.subject, mm.from_addr, mm.sent_at, mm.sort_at, mm.stored_path,
           mm.in_reply_to, mm.thread_id, mm.thread_tag, mm.crypt_version, mm.sealed_meta
    FROM messages mm WHERE mm.sha256 = c.sha AND mm.store_id = c.store_id
    LIMIT 1) m
WHERE (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
  AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz)
ORDER BY m.store_id
LIMIT 1;

-- name: ListLocations :many
-- The locations of a message in the scope's accounts, current ones first.
-- A location is superseded when the folder's UIDVALIDITY changed since it
-- was stored: the server renumbered the folder, and the rescan added a new
-- location for every message still there. Superseded locations stay as
-- history. Envelopes come only from envelope_accounts, the viewer's own
-- smtp accounts. Only locations in the scope's folders, of a message in its
-- period (#393). The locations are found as in GetMessageSummary: per
-- folder of the scope, never by the hash alone. Runs after LocalHashLookup.
SELECT a.id AS account_id, a.name AS account, u.id AS owner_id, u.name AS owner,
       f.name AS folder, l.uid, l.flags, l.internal_date,
       (l.uidvalidity <> f.uidvalidity)::boolean AS superseded, l.gone_at,
       -- A present location was seen at the folder's last reconcile.
       (CASE WHEN l.gone_at IS NULL AND l.uidvalidity = f.uidvalidity
             THEN GREATEST(l.last_seen_at, f.last_reconciled_at)
             ELSE l.last_seen_at END)::timestamptz AS last_seen_at,
       -- The SMTP envelope of locations in smtp accounts.
       e.location_id AS envelope_location, e.mail_from, e.rcpt_to, e.received_at, e.client_ip, e.helo,
       -- A sealed envelope (#22) has NULL mail_from and rcpt_to and an
       -- empty helo; its content is in sealed, opened in Go.
       e.crypt_version AS envelope_crypt_version, e.sealed AS envelope_sealed,
       -- A location in an smtp account without an envelope came from a
       -- fill or an import of files: ReceiveMessage always writes one.
       (a.kind = 'smtp' AND NOT EXISTS (SELECT 1 FROM envelopes fe WHERE fe.location_id = l.id))::boolean AS filled,
       -- The fill it came from, if still known: its mailbox.
       sf.id AS fill_id, sf.username AS fill_username, sf.host AS fill_host,
       -- The import of files it came from, if still known: its label.
       si.id AS import_id, si.label AS import_label,
       -- The end of the retention period (#55); pgx cannot scan infinity
       -- into a time, so "no rule" is a flag.
       (r.until = 'infinity')::boolean AS kept_forever,
       LEAST(r.until, '9999-12-31')::timestamptz AS retain_until,
       location_held(l.message_sha256, l.folder_id, m.sent_at, l.internal_date)::boolean AS on_hold
FROM message_locations l
JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
JOIN users u ON u.id = a.owner_id
LEFT JOIN envelopes e ON e.location_id = l.id AND f.account_id = ANY (@envelope_accounts::bigint[])
LEFT JOIN smtp_fills sf ON sf.id = l.fill_id
LEFT JOIN smtp_imports si ON si.id = l.import_id
CROSS JOIN LATERAL (SELECT location_retain_until(l.folder_id, m.sent_at, l.internal_date, m.created_at) AS until) r
WHERE l.id = ANY (ARRAY(
      SELECT l.id
      FROM unnest(ARRAY[@sha256::bpchar]) AS s (sha)
      CROSS JOIN LATERAL (
          SELECT pf.id FROM folders pf
          WHERE pf.account_id = ANY (@accounts::bigint[])
            AND (pf.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR pf.id = ANY (@scope_folders::bigint[]) OR pf.account_id = ANY (@scope_address_accounts::bigint[]))
          OFFSET 0) p
      CROSS JOIN LATERAL (
          SELECT pl.id, pl.folder_id, pl.store_id FROM message_locations pl
          WHERE pl.folder_id = p.id AND pl.message_sha256 >= s.sha AND pl.message_sha256 <= s.sha
          OFFSET 0) l
      JOIN folders f ON f.id = l.folder_id
      WHERE f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))))
  AND f.account_id = ANY (@accounts::bigint[])
  AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))
  AND (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
  AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz)
ORDER BY superseded, a.name, u.name, a.id, f.name;

-- name: ListFolderCounts :many
-- The scope's accounts with their folders and the number of distinct
-- messages per folder, like the folder's message list: a message with an
-- old and a new location (after a UIDVALIDITY change) counts once. The
-- subquery per folder uses message_locations_folder_sha_idx; a
-- count(DISTINCT) over the grouped join is about 20 times slower on large
-- archives. Accounts are told apart by ID: two owners may both have an
-- account of the same name. Only the scope's folders, and with a period
-- (#393) only its messages; without one the period check is skipped. How
-- the account signs in (pklnx/archivum#3) goes to share recipients too:
-- they see "Sign-in needed". So does the account's content encryption
-- (#22): their search changes in an encrypted account.
SELECT a.id, a.name AS account, u.id AS owner_id, u.name AS owner,
       a.enabled, (a.removed_at IS NOT NULL)::boolean AS removed, a.kind,
       a.auth, a.oauth_provider, (a.oauth_refused_at IS NOT NULL)::boolean AS oauth_refused,
       a.content_encryption,
       f.name AS folder,
       (SELECT count(*) FROM (
            SELECT DISTINCT l.message_sha256 FROM message_locations l
            WHERE l.folder_id = f.id
              AND (sqlc.narg(scope_after)::timestamptz IS NULL AND sqlc.narg(scope_before)::timestamptz IS NULL
                   OR EXISTS (SELECT 1 FROM messages pm WHERE pm.sha256 = l.message_sha256 AND pm.store_id = l.store_id
                                AND (sqlc.narg(scope_after)::timestamptz IS NULL OR pm.sort_at >= sqlc.narg(scope_after)::timestamptz)
                                AND (sqlc.narg(scope_before)::timestamptz IS NULL OR pm.sort_at < sqlc.narg(scope_before)::timestamptz)))) d
       )::bigint AS messages,
       f.last_synced_at, f.last_reconciled_at, f.delimiter
FROM accounts a
JOIN users u ON u.id = a.owner_id
LEFT JOIN folders f ON f.account_id = a.id
     AND (a.id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]))
WHERE a.id = ANY (@accounts::bigint[])
ORDER BY u.name, a.name, a.id, f.name;

-- name: EnvelopeMatches :many
-- Messages with an envelope recipient matching the to: filter in one of
-- envelope_accounts (the viewer's own smtp accounts), up to row_limit;
-- uses envelopes_rcpt_trgm_idx, and for a sealed envelope (#22) the tokens
-- of the filter's words (envelopes_rcpt_tokens_idx).
SELECT DISTINCT rl.message_sha256 FROM envelopes re
JOIN message_locations rl ON rl.id = re.location_id
JOIN folders rf ON rf.id = rl.folder_id
WHERE rf.account_id = ANY (@envelope_accounts::bigint[])
  AND (re.crypt_version = 0 AND re.rcpt_text ILIKE @pattern::text
       OR re.crypt_version > 0 AND re.rcpt_tokens @@ sqlc.narg(tokens)::text::tsquery)
LIMIT @row_limit;

-- name: SearchTokenInput :one
-- What a search needs for its token arms (#22): whether an account of the
-- scope has content encryption other than off (its store may hold sealed
-- rows), and the query of each configuration as text, which Go parses
-- and turns into tokens. Nothing is stored.
SELECT EXISTS (SELECT 1 FROM accounts a WHERE a.id = ANY (@account_ids::bigint[]) AND a.content_encryption <> 'off')::boolean AS sealed,
       coalesce(websearch_to_tsquery('simple', sqlc.narg(query)::text)::text, '')::text AS simple,
       coalesce(websearch_to_tsquery('german', sqlc.narg(query)::text)::text, '')::text AS german,
       coalesce(websearch_to_tsquery('english', sqlc.narg(query)::text)::text, '')::text AS english;

-- name: Headlines :many
-- The snippets of a query on decrypted texts (#22): the bodies of sealed
-- rows and the texts of sealed attachments of a page, passed as
-- parameters and marked exactly as SearchMessages and AttachmentSnippets
-- mark plaintext. Nothing is stored. ord counts from 1.
SELECT u.ord::bigint AS ord,
       ts_headline('german', u.body,
           websearch_to_tsquery('simple', @query::text) ||
           websearch_to_tsquery('german', @query::text) ||
           websearch_to_tsquery('english', @query::text),
           'MaxFragments=1, MaxWords=30, MinWords=12, StartSel=' || chr(57344) || ', StopSel=' || chr(57345))::text AS snippet
FROM unnest(@bodies::text[]) WITH ORDINALITY AS u (body, ord)
ORDER BY u.ord;

-- name: ListShareOnlyLocations :many
-- For the given messages, the shared accounts through which the viewer
-- sees each of them, for those the viewer finds in none of own_accounts:
-- one row per (message, account). Each hash is looked up on its own
-- through message_locations_sha_idx; OFFSET 0 keeps the planner from
-- reading the locations of the accounts instead. The shared locations are
-- those of the scope's folders, of a message in its period (#393).
SELECT DISTINCT x.sha256::text AS sha256, x.account_id, x.owner_id
FROM unnest(@shas::bpchar[]) AS s (sha)
CROSS JOIN LATERAL (
    SELECT l.message_sha256 AS sha256, f.account_id, a.owner_id::bigint AS owner_id
    FROM message_locations l
    JOIN folders f ON f.id = l.folder_id
    JOIN accounts a ON a.id = f.account_id
    WHERE l.message_sha256 = s.sha AND f.account_id = ANY (@shared_accounts::bigint[])
      AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))
    OFFSET 0) x
WHERE (sqlc.narg(scope_after)::timestamptz IS NULL AND sqlc.narg(scope_before)::timestamptz IS NULL
       OR EXISTS (SELECT 1 FROM messages pm WHERE pm.sha256 = s.sha
                    AND (sqlc.narg(scope_after)::timestamptz IS NULL OR pm.sort_at >= sqlc.narg(scope_after)::timestamptz)
                    AND (sqlc.narg(scope_before)::timestamptz IS NULL OR pm.sort_at < sqlc.narg(scope_before)::timestamptz)))
  AND NOT EXISTS (
    SELECT 1 FROM message_locations o
    JOIN folders ofo ON ofo.id = o.folder_id
    WHERE o.message_sha256 = s.sha AND ofo.account_id = ANY (@own_accounts::bigint[])
    OFFSET 0)
ORDER BY 1, 2;
