-- Message stores (#35, part 2; migration 00048, internal/store/stores.go).

-- name: StoreSharingShared :many
-- Rows of an active store (not store 0, not retired) with a location of an
-- account of another customer group than the store's. A group store's
-- group is its group_id; an account store's is its account's owner's
-- group, and an account without an owner (or gone) is a group of its own
-- (-id). Never legitimate.
SELECT l.store_id, l.message_sha256::text AS sha256, a.id AS account_id
FROM message_locations l
JOIN message_stores s ON s.id = l.store_id
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
LEFT JOIN users u ON u.id = a.owner_id
LEFT JOIN accounts sa ON sa.id = s.account_id
LEFT JOIN users su ON su.id = sa.owner_id
WHERE l.store_id <> 0 AND s.retired_at IS NULL
  AND coalesce(u.group_id, -a.id) IS DISTINCT FROM
      coalesce(s.group_id, su.group_id, -s.account_id)
GROUP BY l.store_id, l.message_sha256, a.id
ORDER BY l.store_id, l.message_sha256, a.id;

-- name: StoreSharingStray :many
-- Holdings that differ from the aggregate of the locations on other
-- stores' rows (a location without a holding included), and holdings of a
-- store that also has a row of its own of the hash.
WITH agg AS (
    SELECT a.store_id AS holder, l.message_sha256 AS sha, l.store_id AS row_store, count(*)::int AS n
    FROM message_locations l
    JOIN folders f ON f.id = l.folder_id
    JOIN accounts a ON a.id = f.account_id
    WHERE l.store_id <> a.store_id
    GROUP BY a.store_id, l.message_sha256, l.store_id
)
SELECT coalesce(h.row_store_id, g.row_store)::bigint AS row_store_id, coalesce(h.sha256, g.sha)::text AS sha256,
       coalesce(h.store_id, g.holder)::bigint AS holder,
       coalesce(h.locations, 0)::int AS held, coalesce(g.n, 0)::int AS counted
FROM store_holdings h
FULL JOIN agg g ON g.holder = h.store_id AND g.sha = h.sha256 AND g.row_store = h.row_store_id
WHERE h.locations IS DISTINCT FROM g.n
   OR EXISTS (SELECT 1 FROM messages m WHERE m.sha256 = h.sha256 AND m.store_id = h.store_id)
ORDER BY 1, 2, 3;

-- name: StoreSharingPending :many
-- The open work of the split and the separations (part 3): rows with more
-- than one holding, held rows of an active store, and accounts on the
-- store of a group that chose "not allowed".
SELECT h.row_store_id, h.sha256::text AS sha256, 'holders'::text AS reason
FROM store_holdings h
GROUP BY h.row_store_id, h.sha256
HAVING count(*) > 1
UNION ALL
SELECT h.row_store_id, h.sha256::text, 'active'::text
FROM store_holdings h JOIN message_stores r ON r.id = h.row_store_id
WHERE r.retired_at IS NULL
UNION ALL
SELECT a.store_id, ''::text, 'switch'::text
FROM accounts a
JOIN message_stores s ON s.id = a.store_id
JOIN customer_groups g ON g.id = s.group_id
WHERE g.deduplicate = false
ORDER BY 1, 2, 3;
