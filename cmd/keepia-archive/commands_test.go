package main

import (
	"testing"

	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/imapsync"
	"github.com/keepia/archive/internal/store"
)

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"INBOX":            "INBOX",
		"me@example.com":   "me@example.com",
		"[Gmail]/All Mail": "'[Gmail]/All Mail'",
		"Bob's":            `'Bob'\''s'`,
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExclusionHint(t *testing.T) {
	t.Setenv(config.EnvCommand, "./ka")
	folders := []imapsync.Folder{
		{Name: "INBOX"},
		{Name: "Spam", Attrs: []string{`\Junk`}},
		{Name: "Gelöschte Elemente", Attrs: []string{`\Trash`}},
	}
	acc := &store.Account{Name: "private", ExcludedFolders: []string{"Archiv"}}
	got := exclusionHint(acc, folders)
	want := "\nhint: Spam, Gelöschte Elemente marked as junk/trash by the server and will be archived.\n" +
		"      To skip them: ./ka account set-folders private --exclude Archiv --exclude Spam --exclude 'Gelöschte Elemente'\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	acc.ExcludedFolders = []string{"Spam", "Gelöschte Elemente"}
	if got := exclusionHint(acc, folders); got != "" {
		t.Errorf("expected no hint when already excluded, got %q", got)
	}
}

// TestCommandName (#585, part 6): hints name keepia-archive without the
// wrapper; ./ka sets the name, and ./ma (its old name, set by a wrapper
// before 1.7) counts as the wrapper too.
func TestCommandName(t *testing.T) {
	for _, c := range []struct {
		env, name string
		wrapper   bool
	}{{"", "keepia-archive", false}, {"./ka", "./ka", true}, {"./ma", "./ma", true}, {"/usr/local/bin/keepia-archive", "/usr/local/bin/keepia-archive", false}} {
		t.Setenv(config.EnvCommand, c.env)
		t.Setenv(config.OldName(config.EnvCommand), "")
		if got := commandName(); got != c.name || viaWrapper() != c.wrapper {
			t.Errorf("%s=%q: commandName %q, viaWrapper %v; want %q, %v", config.EnvCommand, c.env, got, viaWrapper(), c.name, c.wrapper)
		}
	}
}
