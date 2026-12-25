package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
)

// A user's own tags and notes on messages (pklnx/archivum#269), for API
// keys and devices with the scope annotate. The rules a client follows are
// in docs/reference/api.md, "Tags and notes"; the conflict rule and the limits
// of an entry are the store's (ChangeAnnotations).

const actionAnnotationChange = "annotation.change"

// Limits of the requests, per user over all their keys and devices. The
// counters are in memory and start again with the server.
const (
	maxAnnotationHashes = 50
	maxAnnotationBody   = 1 << 20

	annotationLimit  = 60
	annotationWindow = time.Minute
	// annotationDayLimit is about changed messages: they grow the audit log
	// and the change log. The request that reaches it is finished.
	annotationDayLimit  = 50_000
	annotationDayWindow = 24 * time.Hour

	// annotationAnswerTime is how long the answer to a write may take to
	// send. Then it is cut off, and the client repeats the request.
	annotationAnswerTime = 30 * time.Second

	// annotationLockedWait is the Retry-After of a 503.
	annotationLockedWait = 5 * time.Second
)

// The errors of the write that a client may meet at any time.
const (
	errAnnotationsBusy   = "another change of your tags and notes is running"
	errAnnotationsMany   = "too many changes"
	errAnnotationsLocked = "tags and notes cannot be changed right now"
)

var annotationHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// annotationJSON is an entry. Version has the form of the feed's
// annotation (offlineLocationJSON), so that a device can compare the two.
type annotationJSON struct {
	SHA256  string   `json:"sha256"`
	Version string   `json:"version"`
	Tags    []string `json:"tags"`
	// Note and NoteVersion are null without a note.
	Note        *string   `json:"note"`
	NoteVersion *string   `json:"noteVersion"`
	ChangedAt   time.Time `json:"changedAt"`
}

type annotationsJSON struct {
	Annotations []annotationJSON `json:"annotations"`
	// Unreadable are the messages whose entry is damaged: named, so that a
	// device keeps the copy it has.
	Unreadable []string `json:"unreadable"`
	// After continues the walk; null at its end and for named messages.
	After *string `json:"after"`
}

type annotationChangesJSON struct {
	Changes annotationChangeList `json:"changes"`
}

// annotationChangeList ends at the first change too many, which the store
// then refuses: 1 MiB can hold some 350,000 empty ones.
type annotationChangeList []annotationChangeJSON

func (l *annotationChangeList) UnmarshalJSON(data []byte) error {
	*l = (*l)[:0] // a name given twice: the last counts, in the same memory
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	start, err := dec.Token()
	if err != nil || start == nil {
		return err
	}
	if start != json.Delim('[') {
		return errors.New("changes is not a list")
	}
	for dec.More() && len(*l) <= store.MaxAnnotationChanges {
		var c annotationChangeJSON
		if err := dec.Decode(&c); err != nil {
			return err
		}
		*l = append(*l, c)
	}
	return nil
}

type annotationChangeJSON struct {
	SHA256     string          `json:"sha256"`
	AddTags    []string        `json:"addTags"`
	RemoveTags []string        `json:"removeTags"`
	Note       *noteChangeJSON `json:"note"`
}

type noteChangeJSON struct {
	// Text is required: a forgotten one must not delete the note.
	Text *string `json:"text"`
	Base *string `json:"base"`
}

type annotationResultsJSON struct {
	Results []annotationResultJSON `json:"results"`
}

type annotationResultJSON struct {
	SHA256       string          `json:"sha256"`
	Result       string          `json:"result"`
	TagsNotAdded []string        `json:"tagsNotAdded"`
	Note         string          `json:"note,omitempty"`
	Limits       []string        `json:"limits"`
	Current      *annotationJSON `json:"current"`
}

func annotation(a *store.Annotation) *annotationJSON {
	if a == nil {
		return nil
	}
	out := &annotationJSON{SHA256: a.SHA256, Version: a.Version.String(), Tags: list(a.Tags), ChangedAt: a.ChangedAt}
	if a.Note != "" {
		v := a.NoteVersion.String()
		out.Note, out.NoteVersion = &a.Note, &v
	}
	return out
}

// list is l, [] in JSON when it is nil.
func list(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// handleAnnotations is GET /api/annotations: the own entries on the
// messages named with sha256, or a page of the walk over all. A message
// without an entry and one the user does not see are missing alike. The
// read is not recorded: only the author can make it.
func (s *Server) handleAnnotations(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	shas, after := q["sha256"], q.Get("after")
	bad := ""
	switch {
	case len(shas) > maxAnnotationHashes:
		bad = fmt.Sprintf("at most %d values of sha256", maxAnnotationHashes)
	case len(shas) > 0 && q.Has("after"):
		bad = "either sha256 or after"
	case after != "" && !annotationHash.MatchString(after):
		bad = "invalid after"
	}
	for _, sha := range shas {
		if bad == "" && !annotationHash.MatchString(sha) {
			bad = "invalid sha256"
		}
	}
	if bad != "" {
		s.fail(w, r, http.StatusBadRequest, bad, nil)
		return
	}
	var set store.AnnotationSet
	var next string
	var err error
	if len(shas) > 0 {
		set, err = s.store.Annotations(r.Context(), userID(r), shas)
	} else {
		set, next, err = s.store.AnnotationPage(r.Context(), userID(r), after)
	}
	if errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		retryAfter(w, annotationLockedWait)
		s.fail(w, r, http.StatusServiceUnavailable, "the keys of encrypted accounts are not open on the server", err)
		return
	}
	if err != nil {
		s.failAnnotations(w, r, err)
		return
	}
	out := annotationsJSON{Annotations: make([]annotationJSON, 0, len(set.Entries)), Unreadable: list(set.Unreadable)}
	for i := range set.Entries {
		out.Annotations = append(out.Annotations, *annotation(&set.Entries[i]))
	}
	for _, sha := range set.Unreadable {
		s.logUnreadable(r, sha)
	}
	if next != "" {
		out.After = &next
	}
	s.writeJSON(w, http.StatusOK, out)
}

// handleChangeAnnotations is POST /api/annotations: up to 100 changes, all
// in one transaction with their audit entry, and one result per change.
// Every request counts for the minute, only the changed messages for the
// day.
func (s *Server) handleChangeAnnotations(w http.ResponseWriter, r *http.Request) {
	user := strconv.FormatInt(userID(r), 10)
	if ok, wait := s.annotationRate.Allow(user); !ok {
		s.retryLater(w, wait, errAnnotationsMany)
		return
	}
	if wait := s.annotationDay.Blocked(user); wait > 0 {
		s.retryLater(w, wait, errAnnotationsMany)
		return
	}
	body, ok := s.annotationBody(w, r)
	if !ok {
		return
	}
	// One write of a user at a time, from the decoding until its answer is
	// written or cut off: so what it takes in memory is not taken many times
	// over. The body is read before: a slow line keeps no other device
	// waiting while it sends. The end of the answer goes out when the handler
	// has returned, so nobody who has the whole answer finds the place taken.
	if _, taken := s.annotationTurns.LoadOrStore(userID(r), true); taken {
		s.failAnnotations(w, r, store.ErrAnnotationsBusy)
		return
	}
	defer s.annotationTurns.Delete(userID(r))
	results, err := s.changeAnnotations(r, body)
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(annotationAnswerTime)); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	if err != nil {
		s.failAnnotations(w, r, err)
		return
	}
	out := annotationResultsJSON{Results: make([]annotationResultJSON, 0, len(results))}
	changed := 0
	for _, c := range results {
		if c.Changed {
			changed++
		}
		if c.Result == store.AnnotationUnreadable {
			s.logUnreadable(r, c.SHA256)
		}
		out.Results = append(out.Results, annotationResultJSON{
			SHA256: c.SHA256, Result: c.Result, TagsNotAdded: list(c.TagsNotAdded), Note: c.Note, Limits: list(c.Limits), Current: annotation(c.Current),
		})
	}
	s.annotationDay.Add(user, changed)
	s.writeJSON(w, http.StatusOK, out)
}

// annotationBody reads the body of a write, or answers and returns false.
func (s *Server) annotationBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAnnotationBody))
	if _, over := errors.AsType[*http.MaxBytesError](err); over {
		s.fail(w, r, http.StatusRequestEntityTooLarge, "the request body is larger than 1 MiB", nil)
		return nil, false
	}
	if err != nil {
		s.failAnnotations(w, r, annotationBodyError("it ended early"))
		return nil, false
	}
	return body, true
}

// changeAnnotations decodes the body and changes the entries.
func (s *Server) changeAnnotations(r *http.Request, body []byte) ([]store.AnnotationResult, error) {
	changes, err := annotationChanges(body)
	if err != nil {
		return nil, err
	}
	return s.store.ChangeAnnotations(store.WithAudit(r.Context(), s.selfEntry(r, actionAnnotationChange)), userID(r), changes)
}

// annotationBodyError is a body that is refused with 400. It names no text
// and no tag.
type annotationBodyError string

func (e annotationBodyError) Error() string { return "invalid request body: " + string(e) }

// annotationChanges decodes the body of a write. The store checks hashes,
// tags and texts, and the number of changes.
func annotationChanges(body []byte) ([]store.AnnotationChange, error) {
	// The decoder would replace what is not UTF-8, and so change a text.
	if !utf8.Valid(body) || loneSurrogate(body) {
		return nil, annotationBodyError("not UTF-8")
	}
	var in annotationChangesJSON
	if err := decodeStrict(body, &in); err != nil {
		return nil, annotationBodyError(err.Error())
	}
	out := make([]store.AnnotationChange, len(in.Changes))
	for i, c := range in.Changes {
		out[i] = store.AnnotationChange{SHA256: c.SHA256, AddTags: c.AddTags, RemoveTags: c.RemoveTags}
		if c.Note == nil {
			continue
		}
		if c.Note.Text == nil {
			return nil, annotationBodyError("a note without text")
		}
		n := &store.NoteChange{Text: *c.Note.Text}
		if c.Note.Base != nil {
			// Only the form the server sends.
			if err := n.Base.Scan(*c.Note.Base); err != nil || n.Base.String() != *c.Note.Base {
				return nil, annotationBodyError("the base of a note is not a noteVersion")
			}
		}
		out[i].Note = n
	}
	return out, nil
}

// loneSurrogate finds an escape like \ud800 without its other half, which
// stands for no character.
func loneSurrogate(body []byte) bool {
	escaped := func(b []byte) rune {
		if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
			return -1
		}
		n, err := strconv.ParseUint(string(b[2:6]), 16, 16)
		if err != nil {
			return -1
		}
		return rune(n)
	}
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		c := escaped(body[i:])
		if !utf16.IsSurrogate(c) {
			i++ // what is escaped, a backslash too
			continue
		}
		if utf16.DecodeRune(c, escaped(body[i+6:])) == utf8.RuneError {
			return true
		}
		i += 11
	}
	return false
}

// failAnnotations answers an error of the store. The change stays on the
// device and is sent again after Retry-After, unless it is malformed.
func (s *Server) failAnnotations(w http.ResponseWriter, r *http.Request, err error) {
	_, malformed := errors.AsType[annotationBodyError](err)
	switch {
	case malformed, errors.Is(err, store.ErrAnnotationInvalid):
		// The error names no text and no tag.
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
	case errors.Is(err, store.ErrAnnotationsBusy):
		s.retryLater(w, time.Second, errAnnotationsBusy)
	case errors.Is(err, store.ErrAnnotationsLocked), errors.Is(err, contentcrypt.ErrKeysNotOpen):
		retryAfter(w, annotationLockedWait)
		s.fail(w, r, http.StatusServiceUnavailable, errAnnotationsLocked, err)
	case errors.Is(err, store.ErrNotFound):
		// The user was removed after the login.
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+apiKeyRealm+`", error="invalid_token"`)
		msg := "invalid API key"
		if currentDevice(r) != nil {
			msg = "invalid device token"
		}
		s.fail(w, r, http.StatusUnauthorized, msg, nil)
	case errors.Is(err, store.ErrAuditUnavailable):
		retryAfter(w, annotationLockedWait)
		s.failStore(w, r, err)
	default:
		s.failStore(w, r, err)
	}
}

// logUnreadable names a damaged entry for the operator, never its content.
func (s *Server) logUnreadable(r *http.Request, sha string) {
	s.log.Error("tags and note cannot be read", "user_id", userID(r), "message", sha)
}

// retryAfter sets the header and returns its seconds, at least one.
func retryAfter(w http.ResponseWriter, wait time.Duration) int {
	secs := max(1, int(math.Ceil(wait.Seconds())))
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	return secs
}

func (s *Server) retryLater(w http.ResponseWriter, wait time.Duration, msg string) {
	secs := retryAfter(w, wait)
	s.writeJSON(w, http.StatusTooManyRequests, retryJSON{Error: msg, RetryAfter: secs})
}

// decodeStrict reads one JSON value and refuses unknown fields and
// anything after it.
func decodeStrict(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("more than one value")
	}
	return nil
}
