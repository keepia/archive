package oauth

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// ExpiryMargin is how long before its expiry a cached access token is
// no longer used.
const ExpiryMargin = 5 * time.Minute

// TokenStore keeps each account's refresh token (part 3 backs it with the
// database, sealed).
type TokenStore interface {
	// SwapRefreshToken replaces the refresh token of account with next if
	// the stored one is still prev (compare-and-swap) and returns the token
	// stored afterwards: next if it swapped, else the other value, which
	// stays (a lost swap keeps the other value). err only for a failure of
	// the store itself.
	SwapRefreshToken(ctx context.Context, account int64, prev, next Secret) (stored Secret, err error)
}

// AccessToken is an access token with its expiry by the client's clock
// (zero: unknown).
type AccessToken struct {
	Value  Secret
	Expiry time.Time
	// Cached reports that the token came from the cache, not from a
	// refresh in this call: a server that refuses it may take a fresh one
	// (Forget, then AccessToken again).
	Cached bool
}

// Refresher hands out access tokens per account: from its cache while one
// is valid for more than ExpiryMargin, else from a refresh at the
// provider. Access tokens stay in memory only.
//
// Concurrency: refreshes of one account in this process are serialised by
// a per-account lock, so a second caller waits for the first and then
// takes the cached token instead of refreshing with a refresh token that
// was just replaced. Across processes (web server, worker, CLI) the store's
// compare-and-swap decides: when two processes refresh with the same token
// and both get a rotated one, the first swap wins and the second, which
// finds another value stored, keeps it and uses its own access token,
// which is valid too. Microsoft keeps an earlier refresh token valid after
// a rotation, so the value that lost is not needed; Google does not rotate.
//
// After a lost swap the cache serves a caller holding the value found in
// the store. If another process wrote that value for a new grant (a
// reconnect there while this refresh ran), its holder is served this
// process's access token of the old grant until it expires or Forget drops
// it. A reconnect is therefore not served the old grant's token only where
// the process that holds the cache calls Forget for the account.
// Safe for concurrent use.
type Refresher struct {
	client *Client
	store  TokenStore
	log    *slog.Logger

	// mu guards accounts and the cache fields of every entry.
	mu       sync.Mutex
	accounts map[int64]*entry

	// waiting, if set, runs when a caller finds the account's refresh
	// lock taken, before it waits (tests).
	waiting func()
}

// entry is the cache of one account; there is one per account the process
// has asked for, kept for its lifetime.
type entry struct {
	// lock serialises the refreshes of the account: a one-slot semaphore,
	// so a waiting caller can give up with its context.
	lock chan struct{}
	// refresh is the refresh token stored after the refresh that got
	// access, used the refresh token that refresh was made with (the same
	// unless it rotated). The cache serves only a caller holding one of
	// them, never one holding no refresh token: a caller that read the
	// token before a rotation waited for it, while a caller holding
	// another grant's token refreshes (but see the lost swap on
	// Refresher).
	refresh, used Secret
	access        AccessToken
	// gen counts Forget calls; a refresh that ran across one does not
	// fill the cache.
	gen uint64
}

// NewRefresher returns a Refresher for client's provider that stores
// rotated refresh tokens in store. log gets a line per rotation, naming
// the account only; nil discards.
func NewRefresher(client *Client, store TokenStore, log *slog.Logger) *Refresher {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Refresher{client: client, store: store, log: log, accounts: map[int64]*entry{}}
}

func (r *Refresher) entry(account int64) *entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.accounts[account]
	if e == nil {
		e = &entry{lock: make(chan struct{}, 1)}
		r.accounts[account] = e
	}
	return e
}

// AccessToken returns an access token for account, whose stored refresh
// token is refresh. A cached token is returned while it is valid for more
// than ExpiryMargin and refresh is the token it was refreshed with or the
// one stored after that refresh; otherwise it
// refreshes at the provider (TokenTimeout) and, if the provider rotated
// the refresh token, swaps it in the store. A failed refresh drops the
// cache and returns an *Error (see Class); a failure of the store after a
// rotation is returned as is and nothing is cached, so the next call
// refreshes again.
func (r *Refresher) AccessToken(ctx context.Context, account int64, refresh Secret) (AccessToken, error) {
	e := r.entry(account)
	select {
	case e.lock <- struct{}{}:
	default:
		if r.waiting != nil {
			r.waiting()
		}
		select {
		case e.lock <- struct{}{}:
		case <-ctx.Done():
			return AccessToken{}, ctx.Err()
		}
	}
	defer func() { <-e.lock }()

	r.mu.Lock()
	// An empty refresh token is never served (a lost swap may have found
	// the stored token cleared); Refresh refuses it.
	if !e.access.Value.IsZero() && !refresh.IsZero() && (e.refresh.Equal(refresh) || e.used.Equal(refresh)) &&
		r.client.now().Before(e.access.Expiry.Add(-ExpiryMargin)) {
		access := e.access
		r.mu.Unlock()
		access.Cached = true
		return access, nil
	}
	e.access, e.refresh, e.used = AccessToken{}, Secret{}, Secret{}
	gen := e.gen
	r.mu.Unlock()

	tok, err := r.client.Refresh(ctx, refresh)
	if err != nil {
		return AccessToken{}, err
	}
	stored := refresh
	if tok.Rotated {
		stored, err = r.store.SwapRefreshToken(ctx, account, refresh, tok.RefreshToken)
		if err != nil {
			return AccessToken{}, err
		}
		if stored.Equal(tok.RefreshToken) {
			r.log.Info("oauth: stored the rotated refresh token", "provider", r.client.Provider.ID, "account", account)
		} else {
			r.log.Info("oauth: another refresh stored its rotated refresh token first; kept it", "provider", r.client.Provider.ID, "account", account)
		}
	}
	access := AccessToken{Value: tok.AccessToken, Expiry: tok.Expiry}
	// Without a lifetime the token is used once and not cached.
	r.mu.Lock()
	if !tok.Expiry.IsZero() && e.gen == gen {
		e.access, e.refresh, e.used = access, stored, refresh
	}
	r.mu.Unlock()
	return access, nil
}

// Forget drops the cached access token of account: after the IMAP server
// refused it, or when the account's grant is replaced or removed.
// A refresh running meanwhile does not fill the cache.
func (r *Refresher) Forget(account int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.accounts[account]; e != nil {
		e.access, e.refresh, e.used = AccessToken{}, Secret{}, Secret{}
		e.gen++
	}
}
