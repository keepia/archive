package oauth

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
)

// redacted is what a Secret shows instead of its value.
const redacted = "[redacted]"

// errSecretMarshal refuses to encode a Secret: its value never goes into
// JSON or text by accident.
var errSecretMarshal = errors.New("oauth: a secret is not encoded")

// Secret holds a credential: a client secret, a refresh token, an access
// token or a PKCE verifier. Printing it with any fmt verb, logging it with
// slog or encoding it as JSON or text never shows the value; Reveal is
// the only way to read it. The value sits behind a pointer, so even a
// struct that holds a Secret in an unexported field prints an address,
// never the value (fmt does not call methods on unexported fields).
// The zero value is the empty secret.
type Secret struct{ p *string }

// NewSecret wraps v; an empty v gives the empty secret.
func NewSecret(v string) Secret {
	if v == "" {
		return Secret{}
	}
	return Secret{p: &v}
}

// Reveal returns the value, for the one place that sends or stores it.
func (s Secret) Reveal() string {
	if s.p == nil {
		return ""
	}
	return *s.p
}

// IsZero reports whether the secret is empty.
func (s Secret) IsZero() bool { return s.p == nil || *s.p == "" }

// Equal compares two secrets in constant time (for equal lengths).
func (s Secret) Equal(o Secret) bool {
	return subtle.ConstantTimeCompare([]byte(s.Reveal()), []byte(o.Reveal())) == 1
}

// String returns "[redacted]", or "" for the empty secret.
func (s Secret) String() string {
	if s.IsZero() {
		return ""
	}
	return redacted
}

// GoString is String, for %#v.
func (s Secret) GoString() string { return `oauth.Secret("` + s.String() + `")` }

// Format prints String for every verb, so %x or %q cannot show the value.
func (s Secret) Format(f fmt.State, verb rune) {
	if verb == 'v' && f.Flag('#') {
		_, _ = fmt.Fprint(f, s.GoString())
		return
	}
	_, _ = fmt.Fprint(f, s.String())
}

// LogValue keeps the value out of slog output.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalJSON refuses: a secret is never encoded by accident.
func (s Secret) MarshalJSON() ([]byte, error) { return nil, errSecretMarshal }

// MarshalText refuses: a secret is never encoded by accident.
func (s Secret) MarshalText() ([]byte, error) { return nil, errSecretMarshal }
