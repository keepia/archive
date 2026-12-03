package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/testwait"
)

// writeEd25519OnlyKey writes an Ed25519-only key file and signing.pub, as
// an install from before post-quantum attestations has them.
func writeEd25519OnlyKey(t *testing.T, dir string) *attest.Signer {
	t.Helper()
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &attest.Signer{Ed: ed}
	keyPEM, _ := attest.MarshalSigner(s)
	pubPEM, _ := attest.MarshalKeySet(s.Set())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, attest.DefaultKeyFile), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, attest.PublicKeyFile), pubPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestAttestUpgradeCommands (A17, A5): an install with an Ed25519-only key
// is told how to upgrade (status, public-key, the serve log); after
// keygen --rotate, attest writes a post-quantum attestation and the
// checks report what it covers. --public-key keeps the pairing: a format 1
// entry under the hybrid set's Ed25519 key is refused, and conflicting
// files are an error (exit 2).
// Counter-proofs: status without the hint fails "status before"; Add
// errors ignored in loadPublicKeys fails "conflict".
func TestAttestUpgradeCommands(t *testing.T) {
	s := newArchiveSetup(t)
	dir := filepath.Join(s.dataDir, "attest")
	old := writeEd25519OnlyKey(t, dir)
	hint := "Ed25519 only; run " + commandName() + " attest keygen --rotate for post-quantum signatures"

	status := captureStdout(t, func() { _ = runCmd(t, newStatusCmd(), "") })
	if !strings.Contains(status, "attestations: none yet") || !strings.Contains(status, "; "+hint) {
		t.Errorf("status before: %s", status)
	}
	if out, err := runAttestCmd(t, "public-key"); err != nil || strings.Count(out, "BEGIN PUBLIC KEY") != 1 || !strings.Contains(out, "note: "+hint) {
		t.Errorf("public-key before: %v\n%s", err, out)
	}

	// The serve log names the step too.
	a, err := openApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	var written testwait.Signal
	log := slog.New(notifyHandler{Handler: slog.NewTextHandler(&logs, nil), msg: "attestation written", sig: &written})
	a.cfg.AttestInterval = time.Hour
	stop := startAttester(context.Background(), a, log)
	testwait.Until(t, &written, "the first attestation", func() bool {
		n, err := a.store.CountAttestations(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return n == 1
	})
	stop()
	a.close()
	if !strings.Contains(logs.String(), "post_quantum=false") || !strings.Contains(logs.String(), hint) {
		t.Errorf("serve log:\n%s", logs.String())
	}

	out, err := runAttestCmd(t, "keygen", "--rotate")
	if err != nil || !strings.Contains(out, "retired key set (Ed25519 only, still trusted for older attestations):\n"+
		"Ed25519 public key   "+old.Set().EdKey()+"\n\n") {
		t.Fatalf("rotate: %v\n%s", err, out)
	}
	set, err := attest.LoadKeySet(filepath.Join(dir, attest.PublicKeyFile))
	if err != nil || !set.Hybrid() {
		t.Fatalf("signing.pub after rotate: %v", err)
	}
	if out, err := runAttestCmd(t, "check"); err != nil || !strings.Contains(out, "note: the newest attestation #1 has no post-quantum signature; run attest") {
		t.Errorf("check before the anchor: %v\n%s", err, out)
	}
	if out, err := runAttestCmd(t); err != nil || !strings.Contains(out, "attestation #2:") {
		t.Fatalf("attest: %v\n%s", err, out)
	}
	if status := captureStdout(t, func() { _ = runCmd(t, newStatusCmd(), "") }); strings.Contains(status, "Ed25519 only") {
		t.Errorf("status after rotate: %s", status)
	}
	const covered = "note: attestation #1 is covered by the post-quantum signatures of #2 (hash chain)"
	if out, err := runAttestCmd(t, "check"); err != nil || !strings.Contains(out, covered) {
		t.Errorf("check: %v\n%s", err, out)
	}
	if out, err := runAttestCmd(t, "check", "--offline"); err != nil || !strings.Contains(out, covered) || !strings.Contains(out, "offline: no problems") {
		t.Errorf("check --offline: %v\n%s", err, out)
	}

	// --public-key with the whole signing.pub: a format 1 entry signed with
	// the hybrid set's Ed25519 key is refused.
	pubPath := filepath.Join(dir, attest.PublicKeyFile)
	keys, err := loadPublicKeys([]string{pubPath})
	if err != nil {
		t.Fatal(err)
	}
	key, err := attest.LoadSigner(filepath.Join(dir, attest.DefaultKeyFile), dir)
	if err != nil {
		t.Fatal(err)
	}
	forged := attest.Next(nil)
	forged.Time, forged.Leaves = time.Now(), strings.Repeat("0", 64)
	if err := forged.Sign(&attest.Signer{Ed: key.Ed}); err != nil {
		t.Fatal(err)
	}
	if err := forged.Check(keys); !errors.Is(err, attest.ErrEd25519Only) {
		t.Errorf("v1 entry under the hybrid set via --public-key: %v", err)
	}

	// The Ed25519 block of signing.pub alone, next to the whole file: a
	// conflict, exit 2.
	pubPEM, _ := os.ReadFile(pubPath)
	block, _ := pem.Decode(pubPEM)
	lone := filepath.Join(t.TempDir(), "lone.pem")
	if err := os.WriteFile(lone, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = runAttestCmd(t, "check", "--public-key", pubPath, "--public-key", lone)
	if exitCodeOf(err) != exitIncomplete || !strings.Contains(out, "key sets conflict") {
		t.Errorf("conflict: exit %d %v\n%s", exitCodeOf(err), err, out)
	}
	t.Setenv(config.EnvDatabaseURL, "postgres://nobody@127.0.0.1:1/none")
	out, err = runAttestCmd(t, "check", "--offline", "--public-key", pubPath, "--public-key", lone)
	if exitCodeOf(err) != exitIncomplete || !strings.Contains(out, "key sets conflict") {
		t.Errorf("conflict offline: exit %d %v\n%s", exitCodeOf(err), err, out)
	}
}
