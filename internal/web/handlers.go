package web

import (
	"errors"
	"fmt"
	"io"
	gomime "mime"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/store"
)

// maxPartSize limits attachment downloads held in memory.
const maxPartSize = 64 << 20

type statusAccount struct {
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	Enabled    bool       `json:"enabled"`
	Folders    int        `json:"folders"`
	Messages   int64      `json:"messages"`
	LastRunAt  *time.Time `json:"lastRunAt"`
	LastStatus *string    `json:"lastStatus"`
	LastError  *string    `json:"lastError"`
	// FailureStreak and Health as in GET /api/accounts.
	FailureStreak int    `json:"failureStreak"`
	Health        string `json:"health"`
	// SyncEvery and NextAt as in GET /api/accounts (sync.syncEvery,
	// sync.nextAt).
	SyncEvery *string    `json:"syncEvery"`
	NextAt    *time.Time `json:"nextAt"`
	// GoneMessages as in GET /api/accounts.
	GoneMessages int64 `json:"goneMessages"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	owner := userID(r)
	stats, unique, err := s.store.Stats(r.Context(), &owner)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	health, err := s.store.SyncHealth(r.Context(), &owner)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	busy, err := s.loadBusy(r.Context())
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	now := s.currentTime()
	accounts := make([]statusAccount, 0, len(stats))
	for _, st := range stats {
		a := statusAccount{
			Name: st.Account, Kind: string(st.Kind), Enabled: st.Enabled, Folders: st.Folders, Messages: st.Messages,
			LastRunAt: st.LastRunAt, LastStatus: st.LastStatus, LastError: st.LastRunError, Health: store.HealthOK,
			GoneMessages: st.Gone,
		}
		if h := health[st.AccountID]; h != nil {
			a.FailureStreak, a.Health = h.FailureStreak, s.healthState(h, busy, now)
		}
		a.SyncEvery, a.NextAt = s.scheduleFields(archive.ScheduledStats(st))
		accounts = append(accounts, a)
	}
	out := map[string]any{"uniqueMessages": unique, "accounts": accounts}
	// The queue covers every user's mail: admins only.
	if sess := currentSession(r); sess != nil && sess.IsAdmin {
		jobStats, err := s.store.JobStats(r.Context())
		if err != nil {
			s.failStore(w, r, err)
			return
		}
		out["jobs"] = toStatusJobs(jobStats)
		if err := s.storageStatus(r, out); err != nil {
			s.failStore(w, r, err)
			return
		}
	}
	s.writeJSON(w, http.StatusOK, out)
}

type summaryJSON struct {
	ID      string     `json:"id"`
	Size    int64      `json:"size"`
	Subject string     `json:"subject"`
	From    string     `json:"from"`
	SentAt  *time.Time `json:"sentAt"`
	SortAt  time.Time  `json:"sortAt"`
	// Snippet marks query matches with U+E000 (start) and U+E001 (end).
	Snippet       string `json:"snippet,omitempty"`
	HasAttachment bool   `json:"hasAttachment"`
	// Thread is an opaque thread key for ?thread=. Count is the number of
	// matching messages in the thread, in grouped listings only.
	Thread string `json:"thread,omitempty"`
	Count  int64  `json:"count,omitempty"`
	// Gone marks a row that is only in the archive (as with ?gone=1, in the
	// listing's account), in listings only; the message detail leaves it
	// out.
	Gone bool `json:"gone,omitempty"`
	// MatchedAttachment is the attachment a search matched by when the
	// message itself did not match; Snippet then comes from its text. In
	// listings only.
	MatchedAttachment *matchedAttachmentJSON `json:"matchedAttachment,omitempty"`
}

// matchedAttachmentJSON names an attachment by its part index (as in
// parts and /api/messages/{id}/parts/{n}) and file name.
type matchedAttachmentJSON struct {
	Part     int    `json:"part"`
	Filename string `json:"filename"`
}

func toSummary(m store.MessageSummary) summaryJSON {
	j := summaryJSON{
		ID: m.SHA256, Size: m.Size, Subject: m.Subject, From: m.From, SentAt: m.SentAt, SortAt: m.SortAt,
		Snippet: m.Snippet, HasAttachment: m.HasAttachment, Thread: m.Thread, Count: m.Count, Gone: m.Gone,
	}
	if a := m.MatchedAttachment; a != nil {
		j.MatchedAttachment = &matchedAttachmentJSON{Part: a.Part, Filename: a.Filename}
	}
	return j
}

// maxFilterLen is the maximum length in characters of the from, to and
// attachment filters; maxThreadLen the maximum length in bytes of a thread
// key.
const (
	maxFilterLen = 200
	maxThreadLen = 2000
)

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.SearchFilter{
		Query: q.Get("q"), Folder: q.Get("folder"),
		From: q.Get("from"), To: q.Get("to"), Attachment: q.Get("attachment"), Thread: q.Get("thread"),
	}
	if len(f.Thread) > maxThreadLen {
		s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("thread must be at most %d bytes", maxThreadLen), nil)
		return
	}
	var grouped bool
	switch q.Get("group") {
	case "", "0":
	case "1":
		grouped = true
	default:
		s.fail(w, r, http.StatusBadRequest, `group must be "1" or "0"`, nil)
		return
	}
	for _, name := range []string{"from", "to", "attachment"} {
		if utf8.RuneCountInString(q.Get(name)) > maxFilterLen {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("%s must be at most %d characters", name, maxFilterLen), nil)
			return
		}
	}
	switch q.Get("gone") {
	case "", "false", "0":
	case "true", "1":
		f.Gone = true
	default:
		s.fail(w, r, http.StatusBadRequest, `gone must be "true" or "false"`, nil)
		return
	}
	switch q.Get("has") {
	case "":
	case "attachment":
		f.HasAttachment = true
	default:
		s.fail(w, r, http.StatusBadRequest, `has must be "attachment"`, nil)
		return
	}
	var err error
	if f.After, err = parseDate(q.Get("after")); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if f.Before, err = parseDate(q.Get("before")); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if f.After != nil && f.Before != nil && f.After.After(*f.Before) {
		s.fail(w, r, http.StatusBadRequest, "after must not be later than before", nil)
		return
	}
	if f.Limit, err = parseLimit(q.Get("limit"), 50, 200); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if c := q.Get("cursor"); c != "" {
		at, sha, err := decodeCursor(c)
		if err != nil {
			s.fail(w, r, http.StatusBadRequest, "invalid cursor", nil)
			return
		}
		f.CursorAt, f.CursorSHA = &at, sha
	}
	sc, ok := s.requestScope(w, r)
	if !ok {
		return
	}
	// account= names one of the viewer's own accounts by name, or any
	// account they may read as owner/name (#389); an unknown name lists
	// nothing.
	full := sc
	if name := q.Get("account"); name != "" {
		sc = sc.Named(name)
	}
	f.Scope = sc
	// Fetch one extra row to know whether another page exists.
	want := f.Limit
	f.Limit++
	search := s.store.SearchMessages
	if grouped {
		search = s.store.SearchThreads
	}
	rows, err := search(r.Context(), f)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	// The look-ahead row is cut before the entry is written: a shared
	// read counts only the rows that are sent.
	var next *string
	if len(rows) > want {
		rows = rows[:want]
		last := rows[len(rows)-1]
		c := encodeCursor(last.SortAt, last.SHA256)
		next = &c
	}
	shas := make([]string, 0, len(rows))
	for _, m := range rows {
		shas = append(shas, m.SHA256)
	}
	e, ok := s.listEntry(w, r, sc, full, shas)
	if !ok {
		return
	}
	if e != nil && !s.audit(w, r, e) {
		return
	}
	items := make([]summaryJSON, 0, len(rows))
	for _, m := range rows {
		items = append(items, toSummary(m))
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"messages": items, "nextCursor": next})
}

type locationJSON struct {
	Account string `json:"account"`
	// Owner of an account shared with the viewer (#389); null for the
	// viewer's own accounts.
	Owner        *string    `json:"owner"`
	Folder       string     `json:"folder"`
	UID          int64      `json:"uid"`
	Flags        []string   `json:"flags"`
	InternalDate *time.Time `json:"internalDate"`
	// Superseded: from before the folder's UIDVALIDITY changed (renumbered).
	Superseded bool `json:"superseded"`
	// GoneAt: when a reconcile found the location missing on the server
	// (null while it is there, or before the folder was ever reconciled).
	GoneAt *time.Time `json:"goneAt"`
	// LastSeenAt: when the server last listed the location.
	LastSeenAt time.Time `json:"lastSeenAt"`
	// Envelope of a location in an smtp account; null for other kinds.
	Envelope *envelopeJSON `json:"envelope"`
	// Filled: a location in an smtp account copied from IMAP by a fill or
	// imported from files, not received over SMTP; it has no envelope, so
	// BCC recipients are unknown.
	Filled bool `json:"filled"`
	// Fill is the fill a filled location came from: the mailbox it was
	// imported from. Null for other locations and when it is unknown.
	Fill *locationFillJSON `json:"fill"`
	// Import is the import of files a filled location came from: its
	// label. Null for other locations and when it is unknown.
	Import *locationImportJSON `json:"import"`
	// RetainUntil: when the location's retention period ends; null when no
	// rule covers it (kept for ever).
	RetainUntil *time.Time `json:"retainUntil"`
	// OnHold: an active legal hold's filter found it, or an active hold
	// without a filter covers it; false does not mean that it can be
	// deleted. Only for admins, and only on their own locations: a shared
	// account's holds stay with its owner (#389, decision 12).
	OnHold *bool `json:"onHold,omitempty"`
}

// locationFillJSON is the fill a location came from.
type locationFillJSON struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Host     string `json:"host"`
}

// locationImportJSON is the import of files a location came from.
type locationImportJSON struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
}

// envelopeJSON is the SMTP envelope a message arrived with. Recipients are
// the original ones, BCC included.
type envelopeJSON struct {
	MailFrom   string    `json:"mailFrom"`
	RcptTo     []string  `json:"rcptTo"`
	ReceivedAt time.Time `json:"receivedAt"`
	ClientIP   string    `json:"clientIp"`
	HELO       string    `json:"helo"`
}

type partJSON struct {
	Index       int    `json:"index"`
	ContentType string `json:"contentType"`
	Filename    string `json:"filename,omitempty"`
	ContentID   string `json:"contentId,omitempty"`
	Size        int64  `json:"size"`
	Attachment  bool   `json:"attachment"`
	Inline      bool   `json:"inline"`
}

type messageJSON struct {
	summaryJSON
	MessageID string         `json:"messageId"`
	InReplyTo string         `json:"inReplyTo,omitempty"`
	To        string         `json:"to"`
	Cc        string         `json:"cc"`
	DateRaw   string         `json:"dateHeader"`
	Text      string         `json:"text"`
	HasHTML   bool           `json:"hasHtml"`
	Truncated bool           `json:"truncated"`
	Parts     []partJSON     `json:"parts"`
	Locations []locationJSON `json:"locations"`
	// RetainUntil: the latest end of the retention period over the user's
	// locations; null when one of them is kept for ever.
	RetainUntil *time.Time `json:"retainUntil"`
	// OnHold: one of the user's own locations is on legal hold. Only for
	// admins; locations in shared accounts do not count (decision 12).
	OnHold *bool `json:"onHold,omitempty"`
	// RemoteImagesRefused: the HTML body has inline SVG or MathML, so
	// /html?images=1 loads no remote image (foreignContent). The stored
	// body holds "<svg" or "<math" exactly when the served bytes do:
	// inlining, the preamble and the neutralizers add none and split none
	// (FuzzServedMailHTML).
	RemoteImagesRefused bool `json:"remoteImagesRefused"`
}

func (s *Server) handleMessage(w http.ResponseWriter, r *http.Request) {
	sha, ok := s.pathSHA(w, r)
	if !ok {
		return
	}
	sc, ok := s.requestScope(w, r)
	if !ok {
		return
	}
	d, err := s.store.GetMessageDetail(r.Context(), sc, sha)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	open := s.messageEntry(r, "message.open", sha)
	viaLocations(open, sc, d.Locations)
	if !s.audit(w, r, open) {
		return
	}
	m, err := s.parseStored(d.Store, sha)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "cannot read message", err)
		return
	}
	out := messageJSON{
		summaryJSON: toSummary(d.MessageSummary),
		MessageID:   d.MessageID, InReplyTo: d.InReplyTo, To: m.To, Cc: m.Cc, DateRaw: m.Date,
		Text: m.Text, HasHTML: m.HTML != "", RemoteImagesRefused: foreignContent(m.HTML) != "", Truncated: m.Truncated,
		Parts: make([]partJSON, 0, len(m.Parts)), Locations: make([]locationJSON, 0, len(d.Locations)),
		RetainUntil: d.RetainUntil,
	}
	admin := currentSession(r) != nil && currentSession(r).IsAdmin
	if admin {
		held := false
		out.OnHold = &held
	}
	out.Thread = d.Thread
	if out.Text == "" && m.HTML != "" {
		out.Text = mime.HTMLToText(m.HTML)
	}
	for _, p := range m.Parts {
		out.Parts = append(out.Parts, partJSON{
			Index: p.Index, ContentType: p.ContentType, Filename: p.Filename, ContentID: p.ContentID,
			Size: p.Size, Attachment: p.Attachment, Inline: p.Inline,
		})
	}
	for _, l := range d.Locations {
		flags := l.Flags
		if flags == nil {
			flags = []string{}
		}
		lj := locationJSON{
			Account: l.Account, Folder: l.Folder, UID: l.UID, Flags: flags, InternalDate: l.InternalDate, Superseded: l.Superseded,
			GoneAt: l.GoneAt, LastSeenAt: l.LastSeenAt, RetainUntil: l.RetainUntil, Filled: l.Filled,
		}
		if f := l.Fill; f != nil {
			lj.Fill = &locationFillJSON{ID: f.ID, Username: f.Username, Host: f.Host}
		}
		if i := l.Import; i != nil {
			lj.Import = &locationImportJSON{ID: i.ID, Label: i.Label}
		}
		own := l.OwnerID == sc.Viewer
		if !own {
			owner := l.Owner
			lj.Owner = &owner
		}
		if admin && own {
			held := l.OnHold
			lj.OnHold = &held
			*out.OnHold = *out.OnHold || held
		}
		if e := l.Envelope; e != nil {
			lj.Envelope = &envelopeJSON{MailFrom: e.MailFrom, RcptTo: e.RcptTo, ReceivedAt: e.ReceivedAt, HELO: e.HELO}
			if e.ClientIP.IsValid() {
				lj.Envelope.ClientIP = e.ClientIP.String()
			}
			if lj.Envelope.RcptTo == nil {
				lj.Envelope.RcptTo = []string{}
			}
		}
		out.Locations = append(out.Locations, lj)
	}
	s.writeJSON(w, http.StatusOK, out)
}

type conversationEntryJSON struct {
	ID      string     `json:"id"`
	Subject string     `json:"subject"`
	From    string     `json:"from"`
	SentAt  *time.Time `json:"sentAt"`
	SortAt  time.Time  `json:"sortAt"`
	// Relation to the requested message: self, parent, reply or thread.
	Relation string `json:"relation"`
}

func (s *Server) handleConversation(w http.ResponseWriter, r *http.Request) {
	sha, ok := s.pathSHA(w, r)
	if !ok {
		return
	}
	sc, ok := s.requestScope(w, r)
	if !ok {
		return
	}
	c, err := s.store.GetConversation(r.Context(), sc, sha)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	items := make([]conversationEntryJSON, 0, len(c.Messages))
	members := make([]string, 0, len(c.Messages))
	for _, m := range c.Messages {
		items = append(items, conversationEntryJSON{
			ID: m.SHA256, Subject: m.Subject, From: m.From, SentAt: m.SentAt, SortAt: m.SortAt, Relation: m.Relation,
		})
		members = append(members, m.SHA256)
	}
	// Over shared accounts the conversation is a read of its own
	// (message.conversation); over own accounts it stays a page view.
	e, ok := s.conversationEntry(w, r, sc, sha, members)
	if !ok {
		return
	}
	if e != nil && !s.audit(w, r, e) {
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"messages": items, "total": c.Total, "truncated": c.Truncated})
}

// frameSandbox is the sandbox of the HTML mail frame, the same as the
// iframe's attribute in the web UI (MessageView.tsx): the same origin, so
// the app can measure the document, and popups, so links open in a new
// tab. Never allow-scripts: with the same origin it would undo the sandbox.
const frameSandbox = "allow-same-origin allow-popups allow-popups-to-escape-sandbox"

// handleMessageHTML serves the HTML body for display in a sandboxed iframe.
// The Content-Security-Policy forbids scripts, forms, plugins and remote
// content; inline cid: images are embedded as data: URLs. Remote images stay
// blocked (they reveal that a mail was opened) unless the client asks for
// them with ?images=1.
//
// The sandbox allows the same origin, never scripts (#203): the app reads
// the document's height to size the frame to its content. So the mail runs
// with the app's origin, but no script runs in it (no allow-scripts, and
// script-src 'none' as a second layer). Its same-origin requests (images
// after "Load remote images", links) carry the session cookie; the Fetch
// Metadata guard in protect refuses them. No link into the app reaches the
// browser: servedMailHTML renames every href that is not an external
// http(s), mailto: or tel: link (#459), which holds in every engine. The
// app's link blocker in the frame is an extra layer where the engine runs it
// (Chromium; WebKit does not run listeners the app adds to the sandboxed
// document).
//
// The served bytes are built by servedMailHTML: it also neutralizes
// declarative shadow roots and frames (srcdoc and src, #209), which the
// app's link blocker cannot see into or which connect to the sender's host,
// and the attributes with which a mail would change
// how the browser makes requests: resource hints (<link rel>), referrer
// policies (<meta name=referrer>, referrerpolicy) and crossorigin. No
// directive of the CSP reliably governs resource hints, so they are removed
// from the bytes, and Referrer-Policy: no-referrer holds for link clicks and
// for remote <img> and SVG image elements. Some images a mail would load
// through CSS would send the archive's origin even under that policy (a
// mask, in Origin, in Chromium and WebKit; neutralizecss.go), so
// servedMailHTML makes every URL in the mail's CSS inert. With
// ?images=1 no remote image is allowed for this response (img-src stays
// data:) when the served bytes hold "<svg" or "<math" (foreignContent: in
// SVG and MathML x/net/html and the browser can build different trees), or
// when cssFetchSurvivors parses them and finds CSS that could still load
// anything; the audit entry records images_refused: "svg", "math" or
// "css". The mail itself is shown. The message's JSON tells the UI the
// first case in advance (remoteImagesRefused). Only the served rendering
// changes: the stored message, /raw, /parts/{n} and exports keep the
// archived bytes.
func (s *Server) handleMessageHTML(w http.ResponseWriter, r *http.Request) {
	sha, ok := s.pathSHA(w, r)
	if !ok {
		return
	}
	sc, ok := s.requestScope(w, r)
	if !ok {
		return
	}
	d, err := s.store.GetMessageDetail(r.Context(), sc, sha)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	m, err := s.parseStored(d.Store, sha)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "cannot read message", err)
		return
	}
	if m.HTML == "" {
		s.fail(w, r, http.StatusNotFound, "message has no HTML body", nil)
		return
	}
	body, inl, err := servedMailHTML(m.HTML, m.Parts, func() (io.ReadCloser, error) { return s.blobs.OpenMessageIn(d.Store, sha) }, s.mailHosts(r))
	if err != nil {
		s.log.Warn("inline images not read; shown as empty images", "message", sha, "err", err)
	}
	images := r.URL.Query().Get("images") == "1"
	// The checks read exactly the bytes served below, and they run before
	// the audit entry, so the entry records a refusal.
	refused := ""
	if images {
		refused = remoteImagesRefusal(body)
	}
	e := s.messageEntry(r, "message.html", sha)
	viaLocations(e, sc, d.Locations)
	if images {
		e.Detail("images", true)
	}
	if refused != "" {
		e.Detail("images_refused", refused)
		s.log.Info("remote images refused: the mail has inline SVG or MathML, or its CSS could still load an image", "message", sha, "reason", refused)
	}
	e.Detail("inline_images", inl.Inlined)
	if inl.Omitted > 0 {
		e.Detail("inline_omitted", inl.Omitted)
	}
	if !s.audit(w, r, e) {
		return
	}

	// Only data: images (the inlined parts); remote ones only on request,
	// and never for a mail with inline SVG or MathML or whose CSS could
	// still load an image.
	img := "data:"
	if images && refused == "" {
		img += " https: http:"
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	// The sandbox here, not only the iframe's attribute: the browser applies
	// both, and it also holds when the URL is opened on its own.
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'none'; style-src 'unsafe-inline'; img-src "+img+
		"; font-src data:; form-action 'none'; base-uri 'none'; frame-ancestors 'self'"+
		"; sandbox "+frameSandbox)
	h.Set("X-Frame-Options", "SAMEORIGIN")
	_, _ = io.WriteString(w, body)
}

// servedMailHTML builds the bytes handleMessageHTML serves for a mail's HTML
// body: inline images (cid:...) embedded as data: URLs (img-src has no
// 'self', and the Fetch Metadata guard refuses image requests to the API,
// so the frame could not load them from the parts endpoint), then the
// preamble, then neutralizeHTML, then neutralizeCSS. neutralizeHTML renames the attributes that make a
// nested document the app's link blocker cannot reach (#209): declarative
// shadow roots (shadowroot... on <template>) and frames (src..., srcdoc
// among them, on <iframe> and <frame>) get the prefix "data-", so their
// content is not shown and no connection is opened for them. It also
// renames every href and xlink:href that is not an external link (not to
// one of hosts, the app's own host names), and every ping, attributeName and
// http-equiv (#459), so no link in the served HTML points into the app. And
// it renames every rel, referrerpolicy, crossorigin, content,
// attributionsrc, browsingtopics and sharedstoragewritable, so no <link> or
// <meta> takes effect and the mail cannot change how the browser requests.
//
// neutralizeCSS then makes the URLs in the mail's CSS inert: it puts
// "data:," in front of every URL in url() and "_" before the "(" of every
// function not known to load nothing (neutralizecss.go).
//
// Neutralization (neutralizeHTML, then neutralizeCSS) runs last, on exactly
// the bytes that are served: any rewrite after it could change how the
// scanned bytes tokenize. neutralizeCSS only inserts bytes that end no token
// and start none, in any context, and that form no name neutralizeHTML
// renames, so neutralizeHTML is still a fixpoint on its output
// (FuzzServedMailHTML). Its insertions can change what the CSS means only
// where its Tokenizer and the browser disagree on context (inside SVG
// <style>); the parse check in handleMessageHTML covers that. Inlining
// replaces a cid: URL together with the bytes after it up to a quote, white
// space, ")", "<" or ">", "=" and "/" included, so before the rename it
// could turn an attribute value into attribute names. The preamble's tags
// (<base target>, <style>) are candidates of any tag, but hold no attribute
// the rename touches, so they come out as they are. Neither rewrite changes
// any other byte: the output is the inlined mail with the preamble, the
// prefixes and the CSS insertions inserted.
func servedMailHTML(html string, parts []mime.Part, open func() (io.ReadCloser, error), hosts appHosts) (string, inlineResult, error) {
	inl, err := inlineImages(html, parts, open)
	return neutralizeCSS(neutralizeHTML(withPreamble(inl.HTML), hosts)), inl, err
}

func (s *Server) handleMessageRaw(w http.ResponseWriter, r *http.Request) {
	sha, ok := s.pathSHA(w, r)
	if !ok {
		return
	}
	sc, ok := s.requestScope(w, r)
	if !ok {
		return
	}
	d, err := s.store.GetMessageDetail(r.Context(), sc, sha)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	f, err := s.blobs.OpenMessageIn(d.Store, sha)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "cannot read message", err)
		return
	}
	defer func() { _ = f.Close() }()
	raw := s.messageEntry(r, "message.raw", sha)
	viaLocations(raw, sc, d.Locations)
	if !s.audit(w, r, raw) {
		return
	}
	h := w.Header()
	h.Set("Content-Type", "message/rfc822")
	h.Set("Content-Disposition", disposition("attachment", sha[:16]+".eml"))
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-store")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// inlineTypes may be shown in the browser. Everything else is downloaded as
// application/octet-stream, so a mail cannot deliver active content (HTML,
// SVG, scripts) under this origin.
var inlineTypes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
}

func (s *Server) handleMessagePart(w http.ResponseWriter, r *http.Request) {
	sha, ok := s.pathSHA(w, r)
	if !ok {
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 0 {
		s.fail(w, r, http.StatusBadRequest, "invalid part index", nil)
		return
	}
	sc, ok := s.requestScope(w, r)
	if !ok {
		return
	}
	d, err := s.store.GetMessageDetail(r.Context(), sc, sha)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	f, err := s.blobs.OpenMessageIn(d.Store, sha)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "cannot read message", err)
		return
	}
	defer func() { _ = f.Close() }()
	p, data, err := mime.OpenPart(f, n, maxPartSize)
	if errors.Is(err, mime.ErrNoPart) {
		s.fail(w, r, http.StatusNotFound, "no such part", nil)
		return
	}
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "cannot read part", err)
		return
	}
	e := s.messageEntry(r, "message.part", sha)
	viaLocations(e, sc, d.Locations)
	e.Detail("index", p.Index)
	e.Detail("content_type", p.ContentType)
	e.Detail("inline", p.Inline)
	if !s.audit(w, r, e) {
		return
	}
	name := p.Filename
	if name == "" {
		name = fmt.Sprintf("part-%d", p.Index)
	}
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-store")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if inlineTypes[p.ContentType] {
		h.Set("Content-Type", p.ContentType)
		h.Set("Content-Disposition", disposition("inline", name))
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", disposition("attachment", name))
	}
	// Safe: active types are served as octet-stream attachments (see
	// inlineTypes) and the CSP sandboxes the response.
	_, _ = w.Write(data) //nolint:gosec // see comment above
}

// parseStored parses the file of the copy in a message store: the copy
// GetMessageDetail shows (#35).
func (s *Server) parseStored(store int64, sha string) (*mime.Message, error) {
	f, err := s.blobs.OpenMessageIn(store, sha)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return mime.Parse(f), nil
}

// disposition builds a Content-Disposition header, RFC 2231-encoding
// non-ASCII file names.
func disposition(kind, filename string) string {
	if v := gomime.FormatMediaType(kind, map[string]string{"filename": filename}); v != "" {
		return v
	}
	return kind
}

func (s *Server) messageEntry(r *http.Request, action, sha string) *store.AuditEntry {
	e := s.selfEntry(r, action)
	e.SetTarget(store.TargetMessage, sha, "")
	return e
}

// requestScope returns the accounts the request's user may read: their own
// and those shared with them (#389); for an auditor (#393) only the
// accounts, folders and period of the session's grant, all as shared
// accounts, and nothing without an active grant (store.AuditorScope). On
// an error it answers and returns false.
func (s *Server) requestScope(w http.ResponseWriter, r *http.Request) (store.Scope, bool) {
	var sc store.Scope
	var err error
	if sess := currentSession(r); sess != nil && sess.IsAuditor {
		var grant int64 // 0 is no grant: an empty scope
		if sess.GrantID != nil {
			grant = *sess.GrantID
		}
		sc, err = s.store.AuditorScope(r.Context(), sess.UserID, grant)
	} else {
		sc, err = s.store.ViewerScope(r.Context(), userID(r))
	}
	if err != nil {
		s.failStore(w, r, err)
		return store.Scope{}, false
	}
	return sc, true
}
