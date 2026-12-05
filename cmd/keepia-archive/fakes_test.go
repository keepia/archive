package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestNoFakesInTheServer: the server's build imports none of the fakes
// tools/demo signs in with (keepia/archive#3, part 5): the fake OAuth
// provider and the fake XOAUTH2 IMAP server. Its providers are only the
// presets of internal/oauth with their fixed endpoints, so no start of
// the server, whatever its configuration, signs in at a fake.
func TestNoFakesInTheServer(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the go command is needed to list the server's packages: %v", err)
	}
	out, err := exec.Command(goTool, "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	deps := strings.Fields(string(out))
	if !slices.Contains(deps, "github.com/keepia/archive/internal/oauth") {
		t.Fatalf("the list misses internal/oauth: %v", deps)
	}
	for _, fake := range []string{
		"github.com/keepia/archive/internal/oauth/oauthtest",
		"github.com/keepia/archive/internal/imaptest",
	} {
		if slices.Contains(deps, fake) {
			t.Errorf("the server imports %s", fake)
		}
	}
}
