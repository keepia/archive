package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// TestJournaledCandidatesSealedCopies (#22, part 2): the sealed copies of
// one message are bounded before the limit, so many copies of one message
// cannot crowd out another message's candidate. Plaintext copies of equal
// values collapse into one candidate anyway; sealed ones stay apart by
// their rows. Counter-proof, applied and run: drop the bound
// (`r.crypt_version = 0 OR true` in JournaledMatchCandidates): the 30
// copies of the flood fill the limit and the other message has no
// candidate.
func TestJournaledCandidatesSealedCopies(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	st.SetContentKeys(storetest.ContentKeys(t))
	acc := &store.Account{Name: "journal", Enabled: true}
	if err := st.CreateSMTPAccount(ctx, acc, []string{"journal@archive.test"}); err != nil {
		t.Fatal(err)
	}
	storetest.SetContentState(t, url, acc.ID, store.ContentOn)
	sent := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	msg := func(sha, id, subject string) store.MessageMeta {
		return store.MessageMeta{SHA256: sha, Size: 100, StoredPath: sha, SentAt: &sent, MessageID: id, Subject: subject, From: "a@example.com"}
	}
	receive := func(m store.MessageMeta) {
		env := store.Envelope{MailFrom: "a@example.com", RcptTo: []string{"journal@archive.test"}, ReceivedAt: sent, HELO: "mx"}
		if _, err := st.ReceiveMessage(ctx, acc.ID, m, env, present); err != nil {
			t.Fatal(err)
		}
	}
	// The flood: 30 copies of one message, each its own file. The other
	// message sorts after all of them.
	for i := range 30 {
		receive(msg(fmt.Sprintf("a0%062x", i), "flood@example.com", "s"))
	}
	receive(msg("ff"+fmt.Sprintf("%062x", 1), "other@example.com", "other"))
	got, err := st.JournaledCandidates(ctx, acc.ID, []string{"flood@example.com", "other@example.com"}, []time.Time{sent}, 20)
	if err != nil {
		t.Fatal(err)
	}
	flood, other := 0, 0
	for _, c := range got {
		switch c.MessageID {
		case "flood@example.com":
			flood++
		case "other@example.com":
			other++
		}
	}
	if other != 1 || flood == 0 || flood > 3 {
		t.Fatalf("candidates: %d of the flood, %d of the other: %+v", flood, other, got)
	}
}
