package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/oauth2"
)

// Class is what a failed call to a provider means for the account
// (keepia/archive#3, "Error classes").
type Class int

const (
	// ClassFailure is an ordinary failure: a network error, a 5xx answer,
	// temporarily_unavailable, or any answer not classed otherwise. The
	// next sync tries again.
	ClassFailure Class = iota + 1
	// ClassGrantRefused is invalid_grant, interaction_required or
	// consent_required: the grant expired or was revoked, the user has to
	// reconnect the account.
	ClassGrantRefused
	// ClassConfig is invalid_client, unauthorized_client, invalid_scope,
	// invalid_request or invalid_resource: a problem of the server's app
	// registration or configuration. The account is not flagged.
	ClassConfig
)

func (c Class) String() string {
	switch c {
	case ClassFailure:
		return "failure"
	case ClassGrantRefused:
		return "grant refused"
	case ClassConfig:
		return "configuration problem"
	}
	return "unknown"
}

// Sentinels for errors.Is: an *Error matches the one of its class.
var (
	ErrFailure      = errors.New("oauth: provider call failed")
	ErrGrantRefused = errors.New("oauth: grant refused")
	ErrConfig       = errors.New("oauth: configuration problem")
)

// ErrNoRevoke is returned by Revoke for a provider without a revoke
// endpoint (Microsoft).
var ErrNoRevoke = errors.New("oauth: the provider has no revoke endpoint")

// Error is a failed call to a provider's token or revoke endpoint. Its
// message holds the provider, the class, the HTTP status and the OAuth
// error code with a shortened description (cleaned of control characters
// and of the values the request sent), never the response body, a token or
// a secret. Test the class with errors.Is (ErrGrantRefused, ErrConfig,
// ErrFailure) or errors.As.
type Error struct {
	// Provider is the provider's name ("Microsoft").
	Provider string
	// Op is "token" or "revoke".
	Op    string
	Class Class
	// Status is the HTTP status, 0 without an answer.
	Status int
	// Code is the OAuth error code ("invalid_grant"), empty if the answer
	// had none.
	Code string
	// Description is the error_description, shortened to
	// maxDescription characters.
	Description string
	// err is the cause without an answer (network, timeout), for
	// errors.Is(err, context.DeadlineExceeded).
	err error
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s endpoint: %s", e.Provider, e.Op, e.Class)
	switch {
	case e.Code != "" && e.Description != "":
		fmt.Fprintf(&b, " (%s: %s)", e.Code, e.Description)
	case e.Code != "":
		fmt.Fprintf(&b, " (%s)", e.Code)
	case e.Status != 0:
		fmt.Fprintf(&b, " (HTTP %d)", e.Status)
	case e.err != nil:
		fmt.Fprintf(&b, " (%v)", e.err)
	}
	return b.String()
}

// Unwrap returns the cause of a failure without an answer.
func (e *Error) Unwrap() error { return e.err }

// Is matches the sentinel of the error's class.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrFailure:
		return e.Class == ClassFailure
	case ErrGrantRefused:
		return e.Class == ClassGrantRefused
	case ErrConfig:
		return e.Class == ClassConfig
	}
	return false
}

// ClassOf returns the class of err: an *Error's class, ClassFailure for
// any other error, 0 for nil.
func ClassOf(err error) Class {
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Class
	}
	return ClassFailure
}

// classify returns the class of an OAuth error code.
func classify(code string) Class {
	switch code {
	case "invalid_grant", "interaction_required", "consent_required":
		return ClassGrantRefused
	case "invalid_client", "unauthorized_client", "invalid_scope", "invalid_request", "invalid_resource":
		return ClassConfig
	}
	// temporarily_unavailable, server_error, unknown codes, no code.
	return ClassFailure
}

// maxDescription is how many characters of an error_description are kept.
const maxDescription = 200

// maxCode is how many characters of an error code are kept; real codes
// are short.
const maxCode = 64

// clean shortens s to limit characters, turns control and other
// non-printing characters into spaces and replaces every value of sent (the
// secrets of the request) that occurs in it, as it is and in its form
// encoding (the request body), so a provider that echoes a token or the
// request cannot put it into a message.
func clean(s string, limit int, sent []Secret) string {
	for _, v := range sent {
		if r := v.Reveal(); len(r) >= 4 {
			s = strings.ReplaceAll(s, r, redacted)
			if q := url.QueryEscape(r); q != r {
				s = strings.ReplaceAll(s, q, redacted)
			}
		}
	}
	s = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > limit {
		s = string([]rune(s)[:limit]) + "…"
	}
	return s
}

// wrapError turns the error of a call to provider p into an *Error. sent
// are the secrets of the request, removed from any text the provider
// returned. A context error of ctx (the caller cancelled) is returned as
// is, wrapped.
func wrapError(p Provider, op string, err error, sent []Secret) error {
	if err == nil {
		return nil
	}
	e := &Error{Provider: p.Name, Op: op, Class: ClassFailure}
	if re, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		// Never re.Body or re.Error(): they hold the raw answer.
		if re.Response != nil {
			e.Status = re.Response.StatusCode
		}
		e.Code = clean(re.ErrorCode, maxCode, sent)
		e.Description = clean(re.ErrorDescription, maxDescription, sent)
		e.Class = classify(re.ErrorCode)
		return e
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		// The request failed without an answer: keep the cause, not the
		// URL (it holds no secret, but the cause says enough).
		e.err = ue.Err
		if errors.Is(ue.Err, context.DeadlineExceeded) {
			e.err = fmt.Errorf("no answer in time: %w", context.DeadlineExceeded)
		}
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		e.err = err
		return e
	}
	// An answer the library could not use (no access token, not JSON):
	// its message may quote the answer, so it is not kept.
	e.err = errors.New("unusable answer")
	return e
}

// revokeError reads the error of a revoke endpoint's answer (status not
// 2xx): its JSON error code and description if it has them, never the
// body itself.
func revokeError(p Provider, resp *http.Response, sent []Secret) error {
	var body struct {
		Code        string `json:"error"`
		Description string `json:"error_description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
	return &Error{
		Provider: p.Name, Op: "revoke", Status: resp.StatusCode, Class: classify(body.Code),
		Code: clean(body.Code, maxCode, sent), Description: clean(body.Description, maxDescription, sent),
	}
}
