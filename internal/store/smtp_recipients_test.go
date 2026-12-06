package store

import (
	"fmt"
	"slices"
	"testing"
)

// uniqueRecipients merges ignoring case, keeps the order of first
// appearance and what have holds, and stays linear for a journal report's
// 10 000 recipients (keepia/archive#21).
func TestUniqueRecipients(t *testing.T) {
	for _, c := range []struct {
		have, add, want []string
	}{
		{nil, nil, []string{}},
		{nil, []string{"a@x", "B@x", "b@X", "c@x", "A@X"}, []string{"a@x", "B@x", "c@x"}},
		{[]string{"Alice@Example.com", "bob@example.com"}, []string{"ALICE@example.COM", "carol@example.com", "Bob@Example.com"},
			[]string{"Alice@Example.com", "bob@example.com", "carol@example.com"}},
		// What have holds stays as it is, also a duplicate in it.
		{[]string{"a@x", "A@x"}, []string{"a@X", "d@x"}, []string{"a@x", "A@x", "d@x"}},
		// Folding as strings.EqualFold does for the Kelvin sign.
		{[]string{"K@x"}, []string{"k@x"}, []string{"K@x"}},
		// The long s folds to "s" only through its upper case.
		{[]string{"s@x"}, []string{"\u017f@x"}, []string{"s@x"}},
	} {
		if got := uniqueRecipients(c.have, c.add); !slices.Equal(got, c.want) {
			t.Errorf("%q + %q: %q, want %q", c.have, c.add, got, c.want)
		}
	}

	// 10 000 recipients merged into 10 000 others, half of them the same
	// in another case.
	have := make([]string, 10000)
	add := make([]string, 10000)
	for i := range have {
		have[i] = fmt.Sprintf("user%d@example.com", i)
		if i%2 == 0 {
			add[i] = fmt.Sprintf("USER%d@example.com", i)
		} else {
			add[i] = fmt.Sprintf("other%d@example.com", i)
		}
	}
	got := uniqueRecipients(have, add)
	if len(got) != 15000 || got[10000] != "other1@example.com" || got[14999] != "other9999@example.com" {
		t.Errorf("%d recipients, %q … %q", len(got), got[10000], got[len(got)-1])
	}
}
