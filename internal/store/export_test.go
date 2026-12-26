package store

import (
	"context"
	"database/sql"
	"math"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// WithDialForTest is an Open option that replaces the dialer of every
// connection.
func WithDialForTest(d func(ctx context.Context, network, addr string) (net.Conn, error)) Option {
	return func(c *openConfig) { c.dial = d }
}

// BlobLockClass is the first key of the blob lock's advisory lock, for
// tests that take it as a retention run or a purge does.
const BlobLockClass = blobLockClass

// GooseSessionUnlock runs goose's session unlock on conn, for tests.
func GooseSessionUnlock(ctx context.Context, conn *sql.Conn) error {
	return gooseLocker{}.SessionUnlock(ctx, conn)
}

// QueryRowForTest runs a query on a connection of the store's pool.
func (s *Store) QueryRowForTest(ctx context.Context, sql string, args ...any) pgx.Row {
	return s.pool.QueryRow(ctx, sql, args...)
}

// BeginForTest begins a transaction on the store's pool
// (storetest.IntoLegacyStore).
func (s *Store) BeginForTest(ctx context.Context) (pgx.Tx, error) {
	return s.pool.Begin(ctx)
}

// SetMaxEnvelopeMatches changes how many envelope matches a to: filter
// takes as a list, until the returned function restores it.
func SetMaxEnvelopeMatches(n int) (restore func()) {
	old := maxEnvelopeMatches
	maxEnvelopeMatches = n
	return func() { maxEnvelopeMatches = old }
}

// SetHoldMatchPage changes how many search results hold matching stores
// at a time, until the returned function restores it.
func SetHoldMatchPage(n int) (restore func()) {
	old := holdMatchPage
	holdMatchPage = n
	return func() { holdMatchPage = old }
}

// SetAttestChainPage changes how many attestations a page of
// EachAttestation holds, until the returned function restores it.
func SetAttestChainPage(n int32) (restore func()) {
	old := attestChainPage
	attestChainPage = n
	return func() { attestChainPage = old }
}

// RebuildError builds the error of a failed index rebuild.
var RebuildError = rebuildError

// MarkerError builds the error of a rebuild whose marker could not be set.
var MarkerError = markerError

// HoldBlobWaitSlotForTest takes a wait slot of the blob lock until release
// is called.
func (s *Store) HoldBlobWaitSlotForTest(ctx context.Context) (release func(), err error) {
	return s.blobWaitSlot(ctx)
}

// TryBlobWaitSlotForTest takes a wait slot of the blob lock if one is free
// right now, without waiting: ok is false while every slot is held.
func (s *Store) TryBlobWaitSlotForTest() (release func(), ok bool) {
	select {
	case s.blobWait <- struct{}{}:
		return func() { <-s.blobWait }, true
	default:
		return nil, false
	}
}

// AcquiredConnsForTest returns how many connections of the pool are in use.
func (s *Store) AcquiredConnsForTest() int32 {
	return s.pool.Stat().AcquiredConns()
}

// ForMigrationsWithCheckInterval is ForMigrations with another client
// connection check interval.
var ForMigrationsWithCheckInterval = withCheckInterval

// SetGooseLockHolderQuery replaces the query that looks up the holder of
// goose's lock until the returned function restores it.
func SetGooseLockHolderQuery(q string) (restore func()) {
	old := gooseLockHolderQuery
	gooseLockHolderQuery = q
	return func() { gooseLockHolderQuery = old }
}

// WithSessionSettings is an Open option that runs the given statements on
// every new connection, as ForMigrations runs its SETs.
func WithSessionSettings(stmts ...string) Option {
	return func(c *openConfig) { c.settings = append(c.settings, stmts...) }
}

// WithQueryStartHook is an Open option that calls f with the SQL of every
// query when pgx starts it, before pgx checks the query's context and
// sends it (a pgx query tracer).
func WithQueryStartHook(f func(sql string)) Option {
	return func(c *openConfig) { c.tracer = queryStartTracer(f) }
}

// FolderLookupForTest is folderLookup, for tests that run its queries.
func FolderLookupForTest[T any](ctx context.Context, q *db.Queries, fn func() (T, error)) (T, error) {
	return folderLookup(ctx, q, fn)
}

// WithQueryStartArgsHook is like WithQueryStartHook, but f also gets the
// query's arguments, in the order of its placeholders. The statements of a
// batch come between BatchStart and BatchEnd.
func WithQueryStartArgsHook(f func(sql string, args []any)) Option {
	return func(c *openConfig) { c.tracer = queryStartArgsTracer(f) }
}

// WithQueryStartConnHook is like WithQueryStartHook, but f also gets the
// backend process ID of the connection that starts the query.
func WithQueryStartConnHook(f func(pid uint32, sql string)) Option {
	return func(c *openConfig) { c.tracer = queryStartConnTracer(f) }
}

// WithQueryEndHook is an Open option that calls f with the SQL of every
// query when it ends, and the rows its command tag reports (0 for a
// failed query).
func WithQueryEndHook(f func(sql string, rows int64)) Option {
	return func(c *openConfig) { c.tracer = queryEndTracer(f) }
}

type queryEndTracer func(sql string, rows int64)

type traceSQLKey struct{}

func (queryEndTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, traceSQLKey{}, d.SQL)
}

func (f queryEndTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	sql, _ := ctx.Value(traceSQLKey{}).(string)
	f(sql, d.CommandTag.RowsAffected())
}

// GoBDSelectedAmongRowsForTest runs GoBDSelectedAmong over every folder of
// the accounts, without a date scope or a hold, and returns the sort_at
// of each row, in the query's order.
func GoBDSelectedAmongRowsForTest(ctx context.Context, s *Store, accounts []int64, shas []string) ([]time.Time, error) {
	rows, err := s.q.GoBDSelectedAmong(ctx, db.GoBDSelectedAmongParams{
		Shas: shas, MaxLocationID: math.MaxInt64, Accounts: accounts, ScopeAllFolderAccounts: accounts,
		ScopeFolderAccounts: []int64{}, ScopeFolders: []int64{},
	})
	if err != nil {
		return nil, err
	}
	out := make([]time.Time, len(rows))
	for i, r := range rows {
		out[i] = r.SortAt
	}
	return out, nil
}

type queryStartConnTracer func(pid uint32, sql string)

func (f queryStartConnTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	f(conn.PgConn().PID(), d.SQL)
	return ctx
}

func (queryStartConnTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type queryStartArgsTracer func(sql string, args []any)

func (f queryStartArgsTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	f(d.SQL, d.Args)
	return ctx
}

func (queryStartArgsTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// What WithQueryStartArgsHook reports around the statements of a batch.
const (
	BatchStart = "batch"
	BatchEnd   = "endbatch"
)

func (f queryStartArgsTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	f(BatchStart, nil)
	for _, q := range d.Batch.QueuedQueries {
		f(q.SQL, q.Arguments)
	}
	f(BatchEnd, nil)
	return ctx
}

func (queryStartArgsTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (queryStartArgsTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

type queryStartTracer func(sql string)

func (f queryStartTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	f(d.SQL)
	return ctx
}

func (queryStartTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// ScopeIDs and ScopeEnvelopeIDs are the array parameters a scope gives the
// read queries, for plan tests.
func ScopeIDs(sc Scope) []int64         { return sc.ids() }
func ScopeEnvelopeIDs(sc Scope) []int64 { return sc.envelopeIDs() }

// ScopeFolderParams returns the folder predicate's parameters of a scope
// (#393), for plan tests.
func ScopeFolderParams(sc Scope) (allFolderAccounts, folderAccounts, folders []int64) {
	return sc.folderParams()
}

// ShareView is shareView: what an owner sees of another user's read.
var ShareView = shareView

// SetMaxAttachmentMatches changes how many attachment matches a query
// takes as a list, until the returned function restores it.
func SetMaxAttachmentMatches(n int) (restore func()) {
	old := maxAttachmentMatches
	maxAttachmentMatches = n
	return func() { maxAttachmentMatches = old }
}

// AttachmentSnippetsOf runs the attachment snippet step of a listing for
// rows with the given hashes, as if they had matched by an attachment
// only, with the scope's accounts.
func (s *Store) AttachmentSnippetsOf(ctx context.Context, sc Scope, query string, shas []string) ([]MessageSummary, error) {
	rows := make([]MessageSummary, len(shas))
	for i, sha := range shas {
		rows[i].SHA256 = sha
	}
	all, folderAccounts, folders := sc.folderParams()
	p := db.SearchMessagesParams{
		Query: &query, Accounts: sc.ids(), ScopeAllFolderAccounts: all, ScopeFolderAccounts: folderAccounts, ScopeFolders: folders,
	}
	if err := s.searchTokens(ctx, &p, SearchFilter{Query: query}); err != nil {
		return nil, err
	}
	sealed := newSealedSnippets(&query)
	if err := s.attachmentSnippets(ctx, p, shas, rows, sealed); err != nil {
		return nil, err
	}
	return rows, sealed.apply(ctx, s, rows)
}

// RequestUsageRefreshInTxForTest requests a usage snapshot in tx, as a
// move or a purge does in its own transaction: the test keeps tx open to
// play a requester that commits late (#397, part 1).
func RequestUsageRefreshInTxForTest(ctx context.Context, tx pgx.Tx) error {
	return requestUsageRefresh(ctx, db.New(tx))
}

// FoldStorageInTxForTest takes the storage lock in tx and folds there, as
// storage_fold does, so that the test decides when the fold commits.
func FoldStorageInTxForTest(ctx context.Context, tx pgx.Tx) error {
	q := db.New(tx)
	if err := q.LockStorageXact(ctx, storageLockClass); err != nil {
		return err
	}
	_, _, err := foldStorage(ctx, q)
	return err
}

// StorageLockClassForTest is the first key of the storage lock.
const StorageLockClassForTest = storageLockClass

// SetRepairQueueBatch changes how many messages a batch of the attachment
// text repair queues, until the returned function restores it.
func SetRepairQueueBatch(n int32) (restore func()) {
	old := repairQueueBatch
	repairQueueBatch = n
	return func() { repairQueueBatch = old }
}

// SetConvertBatch changes how many locations a batch of ConvertLegacyFill
// copies, until the returned function restores it.
func SetConvertBatch(n int32) (restore func()) {
	old := convertBatch
	convertBatch = n
	return func() { convertBatch = old }
}

// TokenQueryForTest is the query over words (#22) of the tsquery texts of
// the configurations, as tsquery text with each lexeme as it is: "" for a
// query without lexemes, "true" for one a hold widens to true.
func TokenQueryForTest(configs []string, hold bool) (string, error) {
	mode := searchMode
	if hold {
		mode = holdMode
	}
	n, err := fullTextQuery(configs, mode)
	switch {
	case err != nil || n == nil:
		return "", err
	case n.op == tsTrue:
		return "true", nil
	}
	var b strings.Builder
	n.render(&b, func(l string) string { return strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(l) })
	return b.String(), nil
}

// QueryWordsForTest are the words of a filter value for a short field.
func QueryWordsForTest(s string) []string { return queryWords(s) }

// ContentLexemesForTest computes the lexemes of the texts (one row per
// index of the three slices) through contentLexemes, the statement the
// sealed write path runs.
func (s *Store) ContentLexemesForTest(ctx context.Context, subjects, senders, bodies []string) ([][]string, error) {
	in := make([]lexemeInput, len(subjects))
	for i := range in {
		in[i] = lexemeInput{subject: subjects[i], sender: senders[i], body: bodies[i]}
	}
	return contentLexemes(ctx, s.q, in)
}

// PlaceLexemesForTest places the rows of ContentLexemes for n texts.
var PlaceLexemesForTest = placeLexemes

// SetSealedHoldBatch changes how many sealed rows one statement of a
// legal hold's sealed pass evaluates, until the returned function
// restores it.
func SetSealedHoldBatch(n int) (restore func()) {
	old := sealedHoldBatch
	sealedHoldBatch = n
	return func() { sealedHoldBatch = old }
}

// SealedHoldPassForTest runs only the sealed pass of a matching of every
// active filter hold (#22), for the cost test.
func (s *Store) SealedHoldPassForTest(ctx context.Context) (int64, error) {
	holds, err := s.q.ActiveFilterHolds(ctx, nil)
	if err != nil {
		return 0, err
	}
	plans, err := s.holdPlans(ctx, holds)
	if err != nil {
		return 0, err
	}
	pass, err := s.newSealedHoldPass(ctx, plans)
	if err != nil {
		return 0, err
	}
	return pass.run(ctx)
}

// BypassContentForm lets ConvertContent convert without the content form
// lock until restore is called (contentFormBypass).
func BypassContentForm() (restore func()) {
	contentFormBypass.Store(true)
	return func() { contentFormBypass.Store(false) }
}

// SetHoldPassHook sets the function a legal hold's matching runs at its
// stages ("prepared", "plaintext done", "sealed done"), until the returned function
// restores none.
func SetHoldPassHook(f func(stage string)) (restore func()) {
	holdPassHook = f
	return func() { holdPassHook = nil }
}

// ErrContentFormLost is errContentFormLost.
var ErrContentFormLost = errContentFormLost

// ContentFormEndAfterUnlock takes the content form lock as a legal hold
// matching does, unlocks it on the hold's own connection (the session
// stays, the lock is gone) and returns what ending the hold with ctx
// returns. The lock is taken and unlocked without ctx's cancellation, so
// that a cancelled ctx reaches only the end.
func (s *Store) ContentFormEndAfterUnlock(ctx context.Context) error {
	bg := context.WithoutCancel(ctx)
	h, err := s.holdContentForm(bg)
	if err != nil {
		return err
	}
	defer h.release()
	if _, err := h.conn.Exec(bg, "SELECT pg_advisory_unlock_shared($1, 0)", contentFormClass); err != nil {
		return err
	}
	return h.end(ctx)
}

// GrantEventForTest writes one auditor.revoke entry through grantEvent in
// a transaction with the pending entry of ctx, which is written too.
func (s *Store) GrantEventForTest(ctx context.Context, grantID, ownerID, groupID int64) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		return grantEvent(ctx, q, ActionAuditorRevoke, grantID, ownerID, nil, "", groupID, nil)
	})
}

// SetMaxAddressMatches changes how many messages AddressMatches may find
// for a search of a scope of only address accounts to be narrowed to
// them (#128), until the returned function restores it.
func SetMaxAddressMatches(n int) (restore func()) {
	old := maxAddressMatches
	maxAddressMatches = n
	return func() { maxAddressMatches = old }
}

// SetAddressPathHook makes every search of a scope with address accounts
// report whether it was narrowed to AddressMatches (#128), until the
// returned function removes the hook.
func SetAddressPathHook(hook func(narrowed bool)) (restore func()) {
	old := addressPathHook
	addressPathHook = hook
	return func() { addressPathHook = old }
}

// AttachmentQueriesForTest runs AttachmentMatches and AttachmentSnippets
// for sc with the plaintext query arms only (no tokens): the hashes the
// first finds, and those of the second among shas (#128,
// TestAddressAttachmentQueries).
func (s *Store) AttachmentQueriesForTest(ctx context.Context, sc Scope, query string, shas []string) (matches, snippets []string, err error) {
	all, folderAccounts, folders := sc.folderParams()
	ap, err := s.addressParams(sc)
	if err != nil {
		return nil, nil, err
	}
	matches, err = s.q.AttachmentMatches(ctx, db.AttachmentMatchesParams{
		Query: query, Accounts: sc.ids(), RowLimit: 1000,
		ScopeAllFolderAccounts: all, ScopeFolderAccounts: folderAccounts, ScopeFolders: folders, ScopeAfter: sc.after, ScopeBefore: sc.before,
		ScopeAddressAccounts: ap.accounts, ScopeAddressKeys: ap.keys, ScopeAddressFrom: ap.from, ScopeAddressUntil: ap.until,
	})
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.q.AttachmentSnippets(ctx, db.AttachmentSnippetsParams{
		Query: query, Shas: shas, Accounts: sc.ids(),
		ScopeAllFolderAccounts: all, ScopeFolderAccounts: folderAccounts, ScopeFolders: folders, ScopeAfter: sc.after, ScopeBefore: sc.before,
		ScopeAddressAccounts: ap.accounts, ScopeAddressKeys: ap.keys, ScopeAddressFrom: ap.from, ScopeAddressUntil: ap.until,
	})
	if err != nil {
		return nil, nil, err
	}
	for _, r := range rows {
		snippets = append(snippets, strings.TrimRight(r.Sha256, " "))
	}
	return matches, snippets, nil
}

// AuditSubjectsForTest runs auditSubjects for the viewer's current scope
// over message entries of shas: the subjects of the messages the viewer
// may read, by hash.
func (s *Store) AuditSubjectsForTest(ctx context.Context, viewer int64, shas []string) (map[string]string, error) {
	recs := make([]AuditRecord, len(shas))
	for i, sha := range shas {
		recs[i] = AuditRecord{TargetType: TargetMessage, TargetID: sha}
	}
	if err := s.auditSubjects(ctx, viewer, nil, recs); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range recs {
		if r.Subject != "" {
			out[r.TargetID] = r.Subject
		}
	}
	return out, nil
}

// SetLimits lowers the page and scan limits of the offline feed.
func (f *OfflineFeed) SetLimits(page, scan int) { f.pageSize, f.scanLimit = page, scan }

// FeedEntry is a log entry about message SHA, with its locations.
type FeedEntry struct {
	SHA string
	IDs []int64
}

// MessageEntries runs messageEntries over the log: read is told how many
// entries each step asks for, and locate the messages it asks for. It
// returns the locations of each entry of the result, and where it ended, 0
// at the end of the log.
func (f *OfflineFeed) MessageEntries(log []FeedEntry, read func(limit int), locate func(shas []string)) (ids [][]int64, end int64, err error) {
	entries, stop, err := f.messageEntries(feedPosition{}, messageSource{
		read: func(after feedPosition, limit int32) ([]messageEntry, error) {
			read(int(limit))
			var out []messageEntry
			for i := int(after.id); i < len(log) && len(out) < int(limit); i++ {
				out = append(out, messageEntry{feedPosition{id: int64(i + 1)}, messageKey{sha: log[i].SHA}})
			}
			return out, nil
		},
		locate: func(keys []messageKey, found map[messageKey][]int64) error {
			var shas []string
			for _, k := range keys {
				shas = append(shas, k.sha)
				for _, e := range log {
					if e.SHA == k.sha {
						found[k] = e.IDs
					}
				}
			}
			locate(shas)
			return nil
		},
	})
	for _, e := range entries {
		ids = append(ids, e.ids)
	}
	if stop != nil {
		end = stop.id
	}
	return ids, end, err
}

// SetBeforePosition sets what runs between the reading of a page and the
// writing of its position.
func (f *OfflineFeed) SetBeforePosition(fn func()) { f.beforePosition = fn }

// CursorPosition opens a cursor of the offline feed.
func (f *OfflineFeed) CursorPosition(cursor string) (xid uint64, id int64) {
	c, ok := f.openCursor(cursor)
	if !ok {
		panic("the cursor does not open")
	}
	return c.pos.xid, c.pos.id
}

// CursorAt makes a cursor of the epoch and device of another one at a
// position.
func (f *OfflineFeed) CursorAt(cursor string, xid uint64, id int64) string {
	c, ok := f.openCursor(cursor)
	if !ok {
		panic("the cursor does not open")
	}
	v, err := f.sealCursor(c.epoch, c.device, feedPosition{xid: xid, id: id})
	if err != nil {
		panic(err)
	}
	return v
}

// PruneOfflineBatches prunes up to batches batches of size batch.
func (s *Store) PruneOfflineBatches(ctx context.Context, batch int32, batches int) (int64, error) {
	return s.pruneOfflineChanges(ctx, batch, batches)
}

// OfflineStores are the stores whose text entries the feed reads for the
// accounts.
func (s *Store) OfflineStores(ctx context.Context, accounts []int64) ([]int64, error) {
	return s.q.OfflineStores(ctx, accounts)
}

// DeviceRevocationForTest is deviceRevocation, for the test that compares it
// with the conditions in queries/devices.sql.
var DeviceRevocationForTest = deviceRevocation

// SetAnnotationLimits lowers the limits of a user's own tags and notes
// (messages with an entry, bytes) until the returned function restores them.
func SetAnnotationLimits(messages, bytes int64) (restore func()) {
	old := annotationLimits
	annotationLimits.messages, annotationLimits.bytes = messages, bytes
	return func() { annotationLimits = old }
}

// SetAnnotationPages changes how many entries, and how many bytes of them,
// AnnotationPage and the sweep read at a time, until the returned function
// restores it.
func SetAnnotationPages(rows, bytes int64) (restore func()) {
	old := annotationLimits
	annotationLimits.pageRows, annotationLimits.pageBytes, annotationLimits.sweepRows = rows, bytes, int32(rows)
	return func() { annotationLimits = old }
}

// SetAnnotationFormRows changes how many entries a change of form and
// verify read at a time, until the returned function restores it.
func SetAnnotationFormRows(rows int32) (restore func()) {
	old := annotationLimits
	annotationLimits.formRows = rows
	return func() { annotationLimits = old }
}

// Limits of the texts and tokens of the search index (fittext.go,
// content_write.go).
const (
	AlwaysFits     = alwaysFits
	MaxLexemeBytes = maxLexemeBytes
	MaxTokens      = maxTokens
	TermsLeftOut   = termsLeftOut
)

// Shorten is the cut of fitText.
var Shorten = shorten

// TokensForTest are the tokens of a row with these lexemes and this subject.
func TokensForTest(x *contentcrypt.Indexer, lexemes []string, subject string) []string {
	t := newTokenSet(x)
	t.lexemes(lexemes)
	t.words(fieldSubject, subject)
	return t.list()
}
