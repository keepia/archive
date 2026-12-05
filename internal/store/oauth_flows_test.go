package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// flowID is the id of a test flow: the SHA-256 of a state.
func flowID(state string) []byte {
	h := sha256.Sum256([]byte(state))
	return h[:]
}

// TestOAuthFlowReconnectChecks: ReconnectOAuth checks the mailbox under the
// account's lock, whatever the caller checked before: another subject or
// provider, another address or server for a switch, another owner and a
// flow of another account each change nothing and keep the flow; the same
// mailbox replaces the grant once and uses up the flow.
func TestOAuthFlowReconnectChecks(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	kim, err := st.CreateUser(ctx, "kim", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	lee, err := st.CreateUser(ctx, "lee", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	oa := &store.Account{
		Name: "mail", Host: "imap.gmail.com", Port: 993, TLSMode: store.TLSModeTLS, Username: "kim@example.com", Enabled: true,
		Auth: store.AuthOAuth2, OAuthProvider: "google", OAuthSubject: "subject-mail", OwnerID: &kim.ID,
	}
	if err := st.CreateAccountSealed(ctx, oa, func(int64) ([]byte, error) { return []byte("sealed-1"), nil }); err != nil {
		t.Fatal(err)
	}
	pw := &store.Account{Name: "gmail", Host: "imap.gmail.com", Port: 993, TLSMode: store.TLSModeTLS, Username: "Kim@Example.com", Enabled: true, OwnerID: &kim.ID}
	if err := st.CreateAccountSealed(ctx, pw, func(int64) ([]byte, error) { return []byte("sealed-password"), nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ShareAccount(ctx, pw.Ref(), lee.ID); err != nil {
		t.Fatal(err)
	}
	get := func(id int64) *store.Account {
		t.Helper()
		a, err := st.GetAccount(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	begin := func(state string, account int64) {
		t.Helper()
		if err := st.BeginOAuthFlow(ctx, store.OAuthFlow{ID: flowID(state), UserID: kim.ID, AccountID: &account, Provider: "google", VerifierEnc: []byte("v")}); err != nil {
			t.Fatal(err)
		}
	}
	oaBefore, pwBefore := readOAuthColumns(t, conn, oa.ID), get(pw.ID)
	unchanged := func(what string) {
		t.Helper()
		if got := readOAuthColumns(t, conn, oa.ID); !got.sameOAuth(oaBefore) || got.version != oaBefore.version {
			t.Fatalf("%s: OAuth account changed: %+v", what, got)
		}
		if got := get(pw.ID); got.IsOAuth() || !bytes.Equal(got.PasswordEnc, pwBefore.PasswordEnc) || got.Version != pwBefore.Version || got.Host != "imap.gmail.com" {
			t.Fatalf("%s: password account changed: %+v", what, got)
		}
		if _, err := st.GetOAuthFlow(ctx, flowID("r"), kim.ID); err != nil {
			t.Fatalf("%s: the reconnect's flow is gone: %v", what, err)
		}
		if _, err := st.GetOAuthFlow(ctx, flowID("s"), kim.ID); err != nil {
			t.Fatalf("%s: the switch's flow is gone: %v", what, err)
		}
	}
	begin("r", oa.ID)
	begin("s", pw.ID)
	gmail := store.OAuthReconnect{UserID: kim.ID, Provider: "google", Subject: "g-kim", TokenEnc: []byte("new"), Switch: true,
		Email: "kim@example.com", Host: "imap.gmail.com", Port: 993, TLSMode: store.TLSModeTLS}

	for _, c := range []struct {
		name string
		ref  store.AccountRef
		rc   store.OAuthReconnect
		want error
	}{
		{"another subject", oa.Ref(), store.OAuthReconnect{FlowID: flowID("r"), UserID: kim.ID, Provider: "google", Subject: "subject-other", TokenEnc: []byte("new")}, store.ErrOAuthOtherMailbox},
		{"another provider", oa.Ref(), store.OAuthReconnect{FlowID: flowID("r"), UserID: kim.ID, Provider: "microsoft", Subject: "subject-mail", TokenEnc: []byte("new")}, store.ErrOAuthOtherMailbox},
		{"another owner", oa.Ref(), store.OAuthReconnect{FlowID: flowID("r"), UserID: lee.ID, Provider: "google", Subject: "subject-mail", TokenEnc: []byte("new")}, store.ErrNotFound},
		{"the flow of another account", oa.Ref(), store.OAuthReconnect{FlowID: flowID("s"), UserID: kim.ID, Provider: "google", Subject: "subject-mail", TokenEnc: []byte("new")}, store.ErrOAuthFlowGone},
		{"a switch of an OAuth account", oa.Ref(), func() store.OAuthReconnect { rc := gmail; rc.FlowID = flowID("r"); return rc }(), store.ErrStale},
		{"a switch to another address", pw.Ref(), func() store.OAuthReconnect {
			rc := gmail
			rc.FlowID = flowID("s")
			rc.Email = "lee@example.com"
			return rc
		}(), store.ErrOAuthOtherMailbox},
		{"a switch to another server", pw.Ref(), func() store.OAuthReconnect {
			rc := gmail
			rc.FlowID = flowID("s")
			rc.Host = "outlook.office365.com"
			return rc
		}(), store.ErrOAuthSwitchServer},
		{"a reconnect of a password account", pw.Ref(), store.OAuthReconnect{FlowID: flowID("s"), UserID: kim.ID, Provider: "google", Subject: "g-kim", TokenEnc: []byte("new")}, store.ErrStale},
	} {
		if err := st.ReconnectOAuth(ctx, c.ref, c.rc); !errors.Is(err, c.want) {
			t.Fatalf("%s: %v, want %v", c.name, err, c.want)
		}
		unchanged(c.name)
	}

	// The same mailbox: the grant is replaced once.
	rc := store.OAuthReconnect{FlowID: flowID("r"), UserID: kim.ID, Provider: "google", Subject: "subject-mail", TokenEnc: []byte("sealed-2")}
	if err := st.ReconnectOAuth(ctx, oa.Ref(), rc); err != nil {
		t.Fatal(err)
	}
	if got := readOAuthColumns(t, conn, oa.ID); !bytes.Equal(got.enc, []byte("sealed-2")) || got.version != oaBefore.version+1 {
		t.Fatalf("reconnect: %+v", got)
	}
	if err := st.ReconnectOAuth(ctx, get(oa.ID).Ref(), rc); !errors.Is(err, store.ErrOAuthFlowGone) {
		t.Fatalf("used twice: %v", err)
	}
	// The switch, address in another case: no password, the given server.
	rc = gmail
	rc.FlowID = flowID("s")
	if err := st.ReconnectOAuth(ctx, pw.Ref(), rc); err != nil {
		t.Fatal(err)
	}
	if got := get(pw.ID); !got.IsOAuth() || got.OAuthSubject != "g-kim" || len(got.PasswordEnc) != 0 || got.Version != pwBefore.Version+1 || got.Username != "Kim@Example.com" {
		t.Fatalf("switch: %+v", got)
	}
}

// TestOAuthFlowLimitsConcurrent: concurrent starts never exceed the
// limit per user.
func TestOAuthFlowLimitsConcurrent(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	kim, err := st.CreateUser(ctx, "kim", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 3*store.MaxOAuthFlowsPerUser)
	for i := range 3 * store.MaxOAuthFlowsPerUser {
		wg.Go(func() {
			errs <- st.BeginOAuthFlow(ctx, store.OAuthFlow{ID: flowID(fmt.Sprint("state-", i)), UserID: kim.ID, Provider: "google", VerifierEnc: []byte("v")})
		})
	}
	wg.Wait()
	close(errs)
	ok := 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, store.ErrOAuthFlowsPerUser):
			t.Fatal(err)
		}
	}
	if ok != store.MaxOAuthFlowsPerUser {
		t.Fatalf("%d flows started, want %d", ok, store.MaxOAuthFlowsPerUser)
	}
}
