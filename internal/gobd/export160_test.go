package gobd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keepia/archive/internal/attest"
)

// TestVerifyExportOfV160 (#591): an export written by v1.6.0, before the
// product was named keepia Archive, still verifies. Its README and index.xml
// carry the old display texts; format v1 itself is unchanged. The files in
// testdata/export-v1.6.0 were written by the v1.6.0 tag's writer from this
// package's fixture (newFixture, with Software v1.6.0, the full chain and the
// leaves) and are committed byte for byte (testdata/.gitattributes).
func TestVerifyExportOfV160(t *testing.T) {
	dir := filepath.Join("testdata", "export-v1.6.0")
	f := newFixture(t)
	fs, res := verify(t, dir, VerifyOptions{Trusted: f.trusted(), Attestations: f.copyFile(t, f.chain, true)})
	if len(fs) != 0 {
		t.Fatalf("findings:\n%s", strings.Join(kinds(fs), "\n"))
	}
	if res.Messages != 4 || res.Statement == nil || res.Statement.Software != "v1.6.0" || res.Statement.Group.Name != "Meier GmbH" {
		t.Fatalf("result: %+v", res)
	}

	// It is the old wording, so the check above covers the rename: the
	// README and index.xml of v1.6.0 differ from what this code writes.
	readme, err := os.ReadFile(filepath.Join(dir, ReadmeFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(readme, []byte("mail-archive – GoBD-Export (Format v1)\r\n")) {
		t.Fatalf("README.txt is not v1.6.0's: %q", readme[:min(len(readme), 60)])
	}
	st := *res.Statement
	now := Readme(&st, testKey())
	if !strings.HasPrefix(now, "keepia Archive – GoBD-Export (Format v1)\r\n") || strings.Contains(now, "mail-archive") {
		t.Fatalf("README of this code: %q", now[:60])
	}
	for _, want := range []string{
		"- Mit keepia Archive:  keepia-archive export verify <Export>",
		"- With keepia Archive:  keepia-archive export verify <export>",
	} {
		if !strings.Contains(now, want+" ") {
			t.Errorf("README of this code lacks %q", want)
		}
	}
	index, err := os.ReadFile(filepath.Join(dir, IndexFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(index, []byte("<Name>mail-archive v1.6.0</Name>")) || bytes.Equal(index, IndexXML("keepia Archive v1.6.0")) {
		t.Fatal("index.xml is not v1.6.0's")
	}
	if err := checkIndex(bytes.NewReader(IndexXML("keepia Archive v1.6.0"))); err != nil {
		t.Fatalf("index.xml of this code: %v", err)
	}

	// The statement and its signature are format v1's, untouched by the name.
	if !bytes.HasPrefix(res.Statement.Text(), []byte(attest.StatementHeader)) {
		t.Fatalf("statement header: %q", res.Statement.Text()[:30])
	}
}
