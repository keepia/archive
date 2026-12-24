package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"time"

	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/timerange"
)

// The bulk fetch of a device's offline copy (pklnx/archivum#245, part 4):
// texts and envelopes from the database, files from the archive. Both take
// a turn (offlineTurn), say in their last record what they left out, and
// are recorded as device.sync_batch before the first byte. A device goes on
// by asking for what it lacks; the server keeps no state of it.
// docs/development/architecture.md, "Offline copies: the bulk fetch".

// The limits of a request and its answer. They are constants, not
// settings: an answer has to fit into offlineHold on an ordinary line, and
// the texts, which are in memory at once, into the memory of
// docs/guide/operations.md, "Offline copies on devices".
const (
	offlineContentIDs   = 200
	offlineContentBytes = 2 << 20
	offlineRawMessages  = 100
	offlineRawBytes     = 32 << 20
)

const (
	actionSyncBatch = "device.sync_batch"
	// detailHashes is the detail of actionSyncBatch with the messages'
	// SHA-256, which GET /api/audit leaves out (withoutHashes).
	detailHashes = "sha256"
)

type offlineContentRequest struct {
	Text      []int64 `json:"text"`
	Envelopes []int64 `json:"envelopes"`
	MaxBytes  *int64  `json:"maxBytes"`
}

type offlineRawRequest struct {
	SHA256   []string `json:"sha256"`
	MaxBytes *int64   `json:"maxBytes"`
}

// offlineTextJSON is the record of a location's text. Every value is the
// same for a sealed message (#22) and in every store.
type offlineTextJSON struct {
	Type     string `json:"type"` // "text"
	Location int64  `json:"location"`
	SHA256   string `json:"sha256"`
	// Tag is the location's "text" in the feed when the record was read.
	Tag             string                  `json:"tag"`
	Size            int64                   `json:"size"`
	MessageID       string                  `json:"messageId"`
	InReplyTo       string                  `json:"inReplyTo"`
	References      []string                `json:"references"`
	Thread          string                  `json:"thread"`
	Subject         string                  `json:"subject"`
	From            string                  `json:"from"`
	To              string                  `json:"to"`
	Cc              string                  `json:"cc"`
	SentAt          *time.Time              `json:"sentAt"`
	SortAt          *time.Time              `json:"sortAt"`
	AttachmentNames []string                `json:"attachmentNames"`
	HasAttachment   bool                    `json:"hasAttachment"`
	Body            string                  `json:"body"`
	IndexVersion    int                     `json:"indexVersion"`
	Attachments     []offlineAttachmentJSON `json:"attachments"`
}

type offlineAttachmentJSON struct {
	Part     int    `json:"part"`
	Filename string `json:"filename"`
	Status   string `json:"status"`
	Text     string `json:"text"`
}

// offlineEnvelopeJSON is the record of a location's SMTP envelope.
type offlineEnvelopeJSON struct {
	Type     string `json:"type"` // "envelope"
	Location int64  `json:"location"`
	SHA256   string `json:"sha256"`
	// Value is the location's "envelope" in the feed when the record was
	// read.
	Value string `json:"value"`
	envelopeJSON
}

type offlineIDsJSON struct {
	Text      []int64 `json:"text"`
	Envelopes []int64 `json:"envelopes"`
}

// offlineContentEndJSON is the last record of a content answer.
type offlineContentEndJSON struct {
	Type         string         `json:"type"` // "end"
	OverLimit    offlineIDsJSON `json:"overLimit"`
	NotAvailable offlineIDsJSON `json:"notAvailable"`
}

// offlineRawEndJSON is the last part of a raw answer.
type offlineRawEndJSON struct {
	OverLimit    []string `json:"overLimit"`
	TooLarge     []string `json:"tooLarge"`
	NotAvailable []string `json:"notAvailable"`
}

// offlineBatch collects what an answer releases, for its audit entry.
type offlineBatch struct {
	kind           string
	accounts       []int64
	hashes         []string
	seen           map[string]bool
	bytes          int64
	oldest, newest *time.Time
}

func (b *offlineBatch) add(account int64, sha string, at *time.Time, size int64) {
	b.bytes += size
	if !slices.Contains(b.accounts, account) {
		b.accounts = append(b.accounts, account)
	}
	if b.seen == nil {
		b.seen = map[string]bool{}
	}
	if !b.seen[sha] {
		b.seen[sha] = true
		b.hashes = append(b.hashes, sha)
	}
	if at != nil && (b.oldest == nil || at.Before(*b.oldest)) {
		b.oldest = at
	}
	if at != nil && (b.newest == nil || at.After(*b.newest)) {
		b.newest = at
	}
}

// audit records the batch, or answers 503 and returns false.
func (b *offlineBatch) audit(s *Server, w http.ResponseWriter, r *http.Request) bool {
	e := s.selfEntry(r, actionSyncBatch)
	slices.Sort(b.accounts)
	e.Detail("kind", b.kind)
	e.Detail("account_ids", append([]int64{}, b.accounts...))
	e.Detail("messages", len(b.hashes))
	e.Detail("bytes", b.bytes)
	e.Detail(detailHashes, append([]string{}, b.hashes...))
	for k, at := range map[string]*time.Time{"oldest": b.oldest, "newest": b.newest} {
		if at != nil {
			// A date header can name a year that JSON times cannot.
			e.Detail(k, timerange.In(*at, time.UTC))
		}
	}
	return s.audit(w, r, e)
}

// offlineMaxBytes is the limit of an answer: the client's, for a slow line,
// up to the server's.
func (s *Server) offlineMaxBytes(w http.ResponseWriter, r *http.Request, asked *int64, limit int64) (int64, bool) {
	if asked == nil {
		return limit, true
	}
	if *asked < 1 {
		s.fail(w, r, http.StatusBadRequest, "maxBytes must be at least 1", nil)
		return 0, false
	}
	return min(*asked, limit), true
}

// failOfflineFetch answers a failed read of a bulk fetch.
func (s *Server) failOfflineFetch(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrOfflineDevice):
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+apiKeyRealm+`", error="invalid_token"`)
		s.fail(w, r, http.StatusUnauthorized, "invalid device token", nil)
	case errors.Is(err, contentcrypt.ErrKeysNotOpen):
		s.fail(w, r, http.StatusServiceUnavailable, "the keys of encrypted accounts are not open on the server", err)
	default:
		s.failStore(w, r, err)
	}
}

// offlineHeaders are those of an answer with mail in it.
func offlineHeaders(w http.ResponseWriter, contentType string) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "no-store")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
}

// handleOfflineContent is POST /api/offline/content: the texts and
// envelopes of up to 200 locations as NDJSON. It opens no file.
func (s *Server) handleOfflineContent(w http.ResponseWriter, r *http.Request) {
	var in offlineContentRequest
	if !s.decode(w, r, &in) {
		return
	}
	if n := len(in.Text) + len(in.Envelopes); n == 0 || n > offlineContentIDs {
		s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("text and envelopes must name 1 to %d locations together", offlineContentIDs), nil)
		return
	}
	limit, ok := s.offlineMaxBytes(w, r, in.MaxBytes, offlineContentBytes)
	if !ok {
		return
	}
	s.offlineTurn(w, r, func(ctx context.Context) {
		r := r.WithContext(ctx)
		c, err := s.store.OfflineContent(ctx, userID(r), currentDevice(r).ID, store.OfflineIDs{Texts: in.Text, Envelopes: in.Envelopes}, limit)
		if err != nil {
			s.failOfflineFetch(w, r, err)
			return
		}
		// Encoded first: the entry names what is sent.
		batch := offlineBatch{kind: "content"}
		body, err := encodeOfflineContent(c, limit, &batch)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, "internal error", err)
			return
		}
		if !batch.audit(s, w, r) {
			return
		}
		offlineHeaders(w, "application/x-ndjson")
		if _, err := w.Write(body); err != nil { //nolint:gosec // JSON with <, > and & escaped, never shown as HTML
			s.log.Debug("write response", "err", err)
		}
	})
}

// encodeOfflineContent writes the records of c until limit, but always one,
// and the last record. JSON can be longer than the stored text by which
// the store chose them.
func encodeOfflineContent(c *store.OfflineContent, limit int64, batch *offlineBatch) ([]byte, error) {
	// Room for the texts at once: growing step by step would leave several
	// times the answer behind for the garbage collector.
	room := 0
	for i := range c.Texts {
		room += len(c.Texts[i].Body) + 1<<10
		for _, a := range c.Texts[i].Attachments {
			room += len(a.Text)
		}
	}
	out := make([]byte, 0, min(int64(room+room/8), limit+1<<10))
	full := false
	// add reports whether v is in the answer.
	add := func(v any, account int64, sha string, at *time.Time) (bool, error) {
		if full {
			return false, nil
		}
		b, err := encodeJSON(v)
		if err != nil {
			return false, err
		}
		if len(out) > 0 && int64(len(out)+len(b)+1) > limit {
			full = true
			return false, nil
		}
		out = append(append(out, b...), '\n')
		batch.add(account, sha, at, int64(len(b)+1))
		return true, nil
	}
	over := c.OverLimit
	for i := range c.Texts {
		t := &c.Texts[i]
		sent, err := add(offlineText(t), t.AccountID, t.SHA256, t.SortAt)
		if err != nil {
			return nil, err
		}
		if !sent {
			over.Texts = append(over.Texts, t.Location)
		}
	}
	for i := range c.Envelopes {
		e := &c.Envelopes[i]
		sent, err := add(offlineEnvelope(e), e.AccountID, e.SHA256, e.SortAt)
		if err != nil {
			return nil, err
		}
		if !sent {
			over.Envelopes = append(over.Envelopes, e.Location)
		}
	}
	end, err := encodeJSON(offlineContentEndJSON{Type: "end", OverLimit: offlineIDs(over), NotAvailable: offlineIDs(c.NotAvailable)})
	if err != nil {
		return nil, err
	}
	return append(append(out, end...), '\n'), nil
}

func offlineIDs(ids store.OfflineIDs) offlineIDsJSON {
	return offlineIDsJSON{Text: append([]int64{}, ids.Texts...), Envelopes: append([]int64{}, ids.Envelopes...)}
}

func offlineText(t *store.OfflineText) offlineTextJSON {
	out := offlineTextJSON{
		Type: "text", Location: t.Location, SHA256: t.SHA256, Tag: t.Tag, Size: t.Size,
		MessageID: t.MessageID, InReplyTo: t.InReplyTo, References: t.References, Thread: t.Thread,
		Subject: t.Subject, From: t.From, To: t.To, Cc: t.Cc, SentAt: t.SentAt, SortAt: t.SortAt,
		AttachmentNames: t.AttachmentNames, HasAttachment: t.HasAttachment, Body: t.Body, IndexVersion: t.IndexVersion,
		Attachments: make([]offlineAttachmentJSON, 0, len(t.Attachments)),
	}
	for _, a := range t.Attachments {
		out.Attachments = append(out.Attachments, offlineAttachmentJSON{Part: a.Part, Filename: a.Filename, Status: a.Status, Text: a.Text})
	}
	return out
}

func offlineEnvelope(e *store.OfflineEnvelope) offlineEnvelopeJSON {
	out := offlineEnvelopeJSON{
		Type: "envelope", Location: e.Location, SHA256: e.SHA256, Value: e.Value,
		envelopeJSON: envelopeJSON{MailFrom: e.MailFrom, RcptTo: e.RcptTo, ReceivedAt: e.ReceivedAt, HELO: e.HELO},
	}
	if e.ClientIP.IsValid() {
		out.ClientIP = e.ClientIP.String()
	}
	return out
}

// offlineOpenFile is a file of a raw answer.
type offlineOpenFile struct {
	sha string
	*blobstore.Message
}

// handleOfflineRaw is POST /api/offline/raw: the original files of up to
// 100 messages as multipart/mixed. A hash opens nothing by itself: the
// message must be in an account of the user's OfflineScope.
func (s *Server) handleOfflineRaw(w http.ResponseWriter, r *http.Request) {
	var in offlineRawRequest
	if !s.decode(w, r, &in) {
		return
	}
	if len(in.SHA256) == 0 || len(in.SHA256) > offlineRawMessages {
		s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("sha256 must name 1 to %d messages", offlineRawMessages), nil)
		return
	}
	for _, sha := range in.SHA256 {
		if !shaPattern.MatchString(sha) {
			s.fail(w, r, http.StatusBadRequest, "sha256 must hold SHA-256 values in lowercase hex", nil)
			return
		}
	}
	limit, ok := s.offlineMaxBytes(w, r, in.MaxBytes, offlineRawBytes)
	if !ok {
		return
	}
	s.offlineTurn(w, r, func(ctx context.Context) {
		r := r.WithContext(ctx)
		found, err := s.store.OfflineFiles(ctx, userID(r), currentDevice(r).ID, in.SHA256)
		if err != nil {
			s.failOfflineFetch(w, r, err)
			return
		}
		batch := offlineBatch{kind: "raw"}
		files, end := s.openOfflineFiles(ctx, in.SHA256, found, limit, &batch)
		defer func() {
			for _, f := range files {
				_ = f.Close()
			}
		}()
		if ctx.Err() != nil || !batch.audit(s, w, r) {
			return
		}
		if err := sendOfflineFiles(ctx, w, files, end); err != nil {
			// What is sent is no complete answer: cut the connection.
			var damaged *offlineFileError
			if errors.As(err, &damaged) {
				s.log.Error("offline copy: cannot read message", "sha256", damaged.sha, "err", damaged.err)
			}
			panic(http.ErrAbortHandler)
		}
	})
}

// openOfflineFiles opens the files that fit into limit, in the order asked.
// They stay open until they are sent, so the audit entry names exactly
// them, and a file deleted meanwhile is still sent whole.
func (s *Server) openOfflineFiles(ctx context.Context, shas []string, found map[string]store.OfflineFile, limit int64, batch *offlineBatch) ([]offlineOpenFile, offlineRawEndJSON) {
	var files []offlineOpenFile
	end := offlineRawEndJSON{OverLimit: []string{}, TooLarge: []string{}, NotAvailable: []string{}}
	seen, left, full := map[string]bool{}, limit, false
	for _, sha := range shas {
		if seen[sha] || ctx.Err() != nil {
			continue
		}
		seen[sha] = true
		f, ok := found[sha]
		switch {
		case !ok:
			end.NotAvailable = append(end.NotAvailable, sha)
			continue
		case f.Size > limit:
			end.TooLarge = append(end.TooLarge, sha)
			continue
		case full || f.Size > left:
			full = true
			end.OverLimit = append(end.OverLimit, sha)
			continue
		}
		m, err := s.blobs.OpenMessageIn(f.Store, sha)
		if err != nil {
			// Deleted since the snapshot, as retention may; anything else is
			// an error of the archive.
			if !errors.Is(err, fs.ErrNotExist) {
				s.log.Error("offline copy: cannot read message", "sha256", sha, "err", err)
			} else {
				s.log.Warn("offline copy: message file is missing", "sha256", sha)
			}
			end.NotAvailable = append(end.NotAvailable, sha)
			continue
		}
		left -= m.Size()
		files = append(files, offlineOpenFile{sha, m})
		batch.add(f.AccountID, sha, f.SortAt, m.Size())
	}
	return files, end
}

// offlineFileError: a file could not be read to its end, unlike an error
// of the client's connection.
type offlineFileError struct {
	sha string
	err error
}

func (e *offlineFileError) Error() string { return "message " + e.sha + ": " + e.err.Error() }

// Read is the message's, with its errors as offlineFileError.
func (f offlineOpenFile) Read(p []byte) (int, error) {
	n, err := f.Message.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = &offlineFileError{f.sha, err}
	}
	return n, err
}

// sendOfflineFiles streams the files and the last part, which says what was
// left out.
func sendOfflineFiles(ctx context.Context, w http.ResponseWriter, files []offlineOpenFile, end offlineRawEndJSON) error {
	last, err := encodeJSON(end)
	if err != nil {
		return err
	}
	m := multipart.NewWriter(w)
	offlineHeaders(w, "multipart/mixed; boundary="+m.Boundary())
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		p, err := m.CreatePart(textproto.MIMEHeader{
			"Content-Type":        {"message/rfc822"},
			"Content-Length":      {strconv.FormatInt(f.Size(), 10)},
			"Content-Disposition": {disposition("attachment", f.sha+".eml")},
		})
		if err != nil {
			return err
		}
		if n, err := io.Copy(p, f); err != nil {
			return err
		} else if n != f.Size() {
			return &offlineFileError{f.sha, fmt.Errorf("%d bytes, want %d", n, f.Size())}
		}
	}
	p, err := m.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json"}})
	if err != nil {
		return err
	}
	if _, err := p.Write(last); err != nil {
		return err
	}
	return m.Close()
}
