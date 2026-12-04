package store

import (
	"cmp"
	"strconv"
	"strings"
)

// LegacyStore is message store 0 (#35): every message stored before
// message stores existed. Until accounts and groups get stores of their
// own, every message is stored there.
const LegacyStore int64 = 0

// MessageKey identifies a stored copy of a message: its hash in one
// message store. The same bytes can be stored in two stores, as two
// copies with rows, files and jobs of their own.
type MessageKey struct {
	Store  int64
	SHA256 string
}

// LegacyKey is the key of a message in LegacyStore.
func LegacyKey(sha256 string) MessageKey { return MessageKey{Store: LegacyStore, SHA256: sha256} }

// splitKeys returns the stores and hashes of keys as two parallel lists,
// the shape the queries that take a list of keys expect.
func splitKeys(keys []MessageKey) (stores []int64, shas []string) {
	stores = make([]int64, len(keys))
	shas = make([]string, len(keys))
	for i, k := range keys {
		stores[i], shas[i] = k.Store, k.SHA256
	}
	return stores, shas
}

// MessageJobKey is the job key of a message's job: the hash for a copy
// in LegacyStore, as before message stores, so the keys of queued jobs
// stay; "s<store>/<hash>" otherwise. It is the SQL function
// message_job_key (migration 00047).
func MessageJobKey(k MessageKey) string {
	if k.Store == LegacyStore {
		return k.SHA256
	}
	return "s" + strconv.FormatInt(k.Store, 10) + "/" + k.SHA256
}

// ParseMessageJobKey is the inverse of MessageJobKey: it returns the
// copy a message job's key names, and false for a key of another form.
func ParseMessageJobKey(key string) (MessageKey, bool) {
	rest, ok := strings.CutPrefix(key, "s")
	if !ok {
		return LegacyKey(key), len(key) == 64
	}
	id, sha, ok := strings.Cut(rest, "/")
	if !ok || id == "" || id[0] == '0' || len(sha) != 64 {
		return MessageKey{}, false
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != id {
		return MessageKey{}, false
	}
	return MessageKey{Store: n, SHA256: sha}, true
}

// compareKeys orders keys by hash, then store: the order of the walkers'
// cursors.
func compareKeys(a, b MessageKey) int {
	return cmp.Or(cmp.Compare(a.SHA256, b.SHA256), cmp.Compare(a.Store, b.Store))
}
