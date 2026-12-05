package oauth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

// Identity is who signed in, read from the id_token of a code exchange
// (keepia/archive#3, part 4). The token comes straight from the provider's
// token endpoint over TLS, so its signature is not checked; it only names
// the mailbox. No field holds a token.
type Identity struct {
	// Subject is the provider's stable identity of the mailbox: Google's
	// sub; Microsoft's tid and oid joined by "/". Never empty.
	Subject string
	// Email is the email claim, empty without one; EmailVerified its
	// email_verified claim (Microsoft sends none).
	Email         string
	EmailVerified bool
	// PreferredUsername is Microsoft's preferred_username claim (work
	// accounts often have no email claim).
	PreferredUsername string
}

// Username is the suggested user name of the mailbox: the email claim,
// else preferred_username.
func (id *Identity) Username() string {
	if id.Email != "" {
		return id.Email
	}
	return id.PreferredUsername
}

// maxIDToken bounds the id_token read; real ones are a few KiB.
const maxIDToken = 16 << 10

// errNoIdentity is the cause of an exchange whose answer names no mailbox.
var errNoIdentity = errors.New("the answer has no usable id_token")

// identityClaims are the claims read from an id_token.
type identityClaims struct {
	Sub               string `json:"sub"`
	TID               string `json:"tid"`
	OID               string `json:"oid"`
	Email             string `json:"email"`
	EmailVerified     any    `json:"email_verified"`
	PreferredUsername string `json:"preferred_username"`
}

// parseIdentity reads the identity of provider p from a compact JWT. The
// subject must not be empty; for Microsoft it is tid/oid.
func parseIdentity(p Provider, idToken string) (*Identity, error) {
	if idToken == "" || len(idToken) > maxIDToken {
		return nil, errNoIdentity
	}
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return nil, errNoIdentity
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, errNoIdentity
	}
	var c identityClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, errNoIdentity
	}
	id := &Identity{
		Email: strings.TrimSpace(c.Email), PreferredUsername: strings.TrimSpace(c.PreferredUsername),
		EmailVerified: c.EmailVerified == true || c.EmailVerified == "true",
	}
	switch p.ID {
	case Microsoft:
		if c.TID == "" || c.OID == "" || strings.Contains(c.TID, "/") {
			return nil, errNoIdentity
		}
		id.Subject = c.TID + "/" + c.OID
	default:
		id.Subject = c.Sub
	}
	if id.Subject == "" || len(id.Subject) > 255 || strings.ContainsFunc(id.Subject, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return nil, errNoIdentity
	}
	return id, nil
}
