package attest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Tests of format 2 export statements and of the streaming helpers
// (keepia/archive#36, part 2). The test ids (B1, B2, ...) are those of the
// plan.

// signStatement returns sampleStatement signed with s.
func signStatement(t testing.TB, s *Signer) Statement {
	t.Helper()
	st := sampleStatement()
	if err := st.Sign(s); err != nil {
		t.Fatal(err)
	}
	return st
}

// resignStatement signs the statement's text again with s, keeping its own
// format and key fields, as someone holding s's private keys would.
func resignStatement(t testing.TB, st *Statement, s *Signer) {
	t.Helper()
	text := st.Text()
	st.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(s.Ed, text))
	if s.PQ != nil {
		sig, err := s.PQ.Sign(nil, text, &mldsa.Options{Context: statementContext})
		if err != nil {
			t.Fatal(err)
		}
		st.PQSig = base64.StdEncoding.EncodeToString(sig)
	}
}

// flipB64 flips one bit of a base64 value.
func flipB64(t testing.TB, s string) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 1
	return base64.StdEncoding.EncodeToString(b)
}

// TestStatementV2RoundTrip (B1): a statement signed with a hybrid key set
// is format 2: its own header, the alg and pq-key lines inside the signed
// text, and a pq-sig line after sig. It parses back to the same bytes and
// verifies against its trusted key set.
// Counter-proof: writing the pq-key line after sig (outside Text) fails
// the layout check and the key-swap case of TestStatementV2Tamper.
func TestStatementV2RoundTrip(t *testing.T) {
	s := hybrid(t, 1)
	st := signStatement(t, s)
	if !st.V2() || st.Alg != AlgHybrid || st.PQKey != s.Set().PQKey() || st.PQSig == "" {
		t.Fatalf("not format 2: %+v", st)
	}
	text := string(st.Text())
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if lines[0] != "mail-archive export v2" || lines[1] != "alg "+AlgHybrid ||
		lines[len(lines)-2] != "key "+st.Key || lines[len(lines)-1] != "pq-key "+st.PQKey {
		t.Fatalf("text:\n%s", text)
	}
	// Everything but the header and the two key lines is the format 1
	// text of the same fields.
	v1 := sampleStatement()
	v1.Key = st.Key
	if want := strings.TrimPrefix(string(v1.Text()), StatementHeader); !strings.Contains(text, want) {
		t.Fatalf("v2 text lacks the v1 lines:\n%s", text)
	}
	file := st.File()
	if want := text + "sig " + st.Sig + "\npq-sig " + st.PQSig + "\n"; string(file) != want {
		t.Fatalf("file:\n%s", file)
	}
	p, err := ParseStatement(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(p.File(), file) || !p.V2() {
		t.Fatalf("round trip:\n%s", p.File())
	}
	if err := p.Verify(trust(t, s)); err != nil {
		t.Fatal(err)
	}
	if err := p.Verify(nil); err != nil {
		t.Fatalf("against its own keys: %v", err)
	}
	// An Ed25519-only signer and no signer still write format 1.
	if st := signStatement(t, &Signer{Ed: testKey()}); st.V2() || !bytes.HasPrefix(st.File(), []byte(StatementHeader)) {
		t.Fatalf("Ed25519-only: %s", st.File())
	}
	if st := signStatement(t, nil); st.V2() || !strings.HasSuffix(string(st.File()), "key none\nsig none\n") {
		t.Fatalf("unsigned: %s", st.File())
	}
}

// TestStatementV2Tamper (B1, the cases of A2 applied to a statement):
// each change gives a named failure.
// Counter-proof: skipping the ML-DSA verify in Statement.Verify fails
// "ML-DSA flip" and "attestation context".
func TestStatementV2Tamper(t *testing.T) {
	s := hybrid(t, 1)
	trusted := trust(t, s)
	other := hybrid(t, 2)
	for _, c := range []struct {
		name   string
		change func(st *Statement)
		want   string
	}{
		{"Ed25519 flip", func(st *Statement) { st.Sig = flipB64(t, st.Sig) }, "bad Ed25519 signature"},
		{"ML-DSA flip", func(st *Statement) { st.PQSig = flipB64(t, st.PQSig) }, "bad ML-DSA-65 signature"},
		{"drop format 2", func(st *Statement) { st.Format, st.Alg, st.PQKey, st.PQSig = FormatV1, "", "", "" }, "bad Ed25519 signature"},
		{"other alg", func(st *Statement) { st.Alg = "ed25519+slh-dsa" }, `algorithm "ed25519+slh-dsa" is not supported`},
		{"swap pq-key", func(st *Statement) { st.PQKey = other.Set().PQKey() }, "bad Ed25519 signature"},
		{"attestation context", func(st *Statement) {
			sig, err := s.PQ.Sign(nil, st.Text(), &mldsa.Options{Context: attestContext})
			if err != nil {
				t.Fatal(err)
			}
			st.PQSig = base64.StdEncoding.EncodeToString(sig)
		}, "bad ML-DSA-65 signature"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := signStatement(t, s)
			c.change(&st)
			p, err := ParseStatement(st.File())
			if err == nil {
				err = p.Verify(trusted)
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q", err, c.want)
			}
		})
	}
	// A second spelling of a format 2 statement is refused.
	st := signStatement(t, s)
	file := string(st.File())
	for name, f := range map[string]string{
		"space after alg": strings.Replace(file, "alg "+AlgHybrid+"\n", "alg "+AlgHybrid+" \n", 1),
		"no pq-sig":       strings.TrimSuffix(file, "pq-sig "+st.PQSig+"\n"),
		"pq-sig twice":    file + "pq-sig " + st.PQSig + "\n",
		"key none":        strings.Replace(file, "key "+st.Key+"\n", "key none\n", 1),
	} {
		if _, err := ParseStatement([]byte(f)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	// A format 2 statement is always signed: each of these is canonical
	// and passes the "key and sig" check, so only the format 2 rule
	// refuses it.
	// Counter-proof: dropping the "format 2 needs key, pq-key, sig and
	// pq-sig" check in ParseStatement fails both cases (they parse).
	unsigned := strings.Replace(file, "key "+st.Key+"\n", "key none\n", 1)
	unsigned = strings.Replace(unsigned, "sig "+st.Sig+"\n", "sig none\n", 1)
	for name, f := range map[string]string{
		"key none and sig none": unsigned,
		"empty pq-sig":          strings.Replace(file, "pq-sig "+st.PQSig+"\n", "pq-sig \n", 1),
	} {
		if _, err := ParseStatement([]byte(f)); err == nil || !strings.Contains(err.Error(), "format 2 needs key, pq-key, sig and pq-sig") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestStatementPairing (B2): a format 1 statement under the Ed25519 key of
// a hybrid set is refused, and a format 2 one must name the ML-DSA-65 key
// trusted with its Ed25519 key.
// Counter-proof: checking only that the statement's Ed25519 key is trusted
// (membership, as in part 1) fails all three cases.
func TestStatementPairing(t *testing.T) {
	s, other := hybrid(t, 1), hybrid(t, 2)
	trusted := trust(t, s, other)

	// Someone who broke Ed25519 signs a format 1 statement with the set's
	// Ed25519 key.
	v1 := signStatement(t, &Signer{Ed: s.Ed})
	if err := v1.Verify(trusted); !errors.Is(err, ErrEd25519Only) {
		t.Errorf("v1 under a hybrid set: %v", err)
	}
	// A format 2 statement naming another trusted set's ML-DSA key,
	// signed with both private keys.
	v2 := signStatement(t, s)
	v2.PQKey = other.Set().PQKey()
	resignStatement(t, &v2, &Signer{Ed: s.Ed, PQ: other.PQ})
	if err := v2.Verify(trusted); !errors.Is(err, ErrUntrustedKey) || !strings.Contains(err.Error(), "not the one trusted with its Ed25519 key") {
		t.Errorf("v2 naming another set's ML-DSA key: %v", err)
	}
	// A format 2 statement under an Ed25519-only set.
	old := &Signer{Ed: edKey(5)}
	v2 = signStatement(t, &Signer{Ed: old.Ed, PQ: pqKey(t, 5)})
	if err := v2.Verify(trust(t, old)); !errors.Is(err, ErrUntrustedKey) {
		t.Errorf("v2 under an Ed25519-only set: %v", err)
	}
	// The same format 1 statement under an Ed25519-only set passes.
	if v1 := signStatement(t, old); v1.Verify(trust(t, old, s)) != nil {
		t.Errorf("v1 under an Ed25519-only set: %v", v1.Verify(trust(t, old, s)))
	}
}

// TestStatementUnknownFormat (Done-when 5): a statement of another format
// version or algorithm names it and asks for an update; other first lines
// are not a statement.
// Counter-proof: reporting every unknown first line as "not an export
// statement" fails "format 3".
func TestStatementUnknownFormat(t *testing.T) {
	st := signStatement(t, hybrid(t, 1))
	file := string(st.File())
	for _, c := range []struct{ name, data, want string }{
		{"format 3", strings.Replace(file, "export v2\n", "export v3\n", 1),
			"statement: format 3 is not supported by this version of keepia-archive; update it"},
		{"unknown alg", strings.Replace(file, "alg "+AlgHybrid, "alg ed448+ml-dsa-87", 1),
			`statement: algorithm "ed448+ml-dsa-87" is not supported by this version of keepia-archive; update it`},
		{"not a version", strings.Replace(file, "export v2\n", "export vX\n", 1), "statement: not an export statement (first line)"},
		{"attestation", "mail-archive attestation v2\n", "statement: not an export statement (first line)"},
	} {
		if _, err := ParseStatement([]byte(c.data)); err == nil || err.Error() != c.want {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// TestDigest (B6): two entries have the same digest exactly when Same
// holds; every field and both signatures change it.
// Counter-proof: leaving PQSig out of the digest fails "pq_sig".
func TestDigest(t *testing.T) {
	s := hybrid(t, 1)
	base := sampleEntry()
	mustSign(t, &base, s)
	same := base
	if same.Digest() != base.Digest() || !same.Same(&base) {
		t.Fatal("a copy differs")
	}
	resigned := base
	resign(t, &resigned, s)
	for name, change := range map[string]func(e *Entry){
		"seq":      func(e *Entry) { e.Seq++ },
		"time":     func(e *Entry) { e.Time = e.Time.Add(1e9) },
		"messages": func(e *Entry) { e.MessagesCount++ },
		"deletion": func(e *Entry) { e.DeletionsUpto++ },
		"total":    func(e *Entry) { e.Total++ },
		"leaves":   func(e *Entry) { e.Leaves = hashOf("other") },
		"prev":     func(e *Entry) { e.Prev = hashOf("other") },
		"key":      func(e *Entry) { e.Key = EncodeKey(edKey(2).Public().(ed25519.PublicKey)) },
		"pq_key":   func(e *Entry) { e.PQKey = hybrid(t, 2).Set().PQKey() },
		"alg":      func(e *Entry) { e.Alg = "x" },
		"format":   func(e *Entry) { e.Format = FormatV1 },
		"hash":     func(e *Entry) { e.Hash = hashOf("other") },
		"sig":      func(e *Entry) { e.Sig = flipB64(t, e.Sig) },
		"pq_sig":   func(e *Entry) { e.PQSig = resigned.PQSig },
	} {
		e := base
		change(&e)
		if e.Same(&base) {
			t.Fatalf("%s: still Same", name)
		}
		if e.Digest() == base.Digest() {
			t.Errorf("%s: same digest", name)
		}
	}
}

// TestFileReader: the attestation file a line at a time, with the errors
// of ReadFile, line numbers included; a missing file has no entries.
// Counter-proof: counting the line only after parsing it fails the line
// number of "bad line".
func TestFileReader(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ChainFile)
	r, err := OpenFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.Next(); ok || err != nil {
		t.Fatalf("missing file: %v %v", ok, err)
	}
	_ = r.Close()

	var chain []Entry
	var prev *Entry
	for range 3 {
		e := Next(prev)
		e.Time, e.Leaves = sampleEntry().Time, hashOf("leaves")
		mustSign(t, &e, hybrid(t, 1))
		if err := AppendFile(p, &e); err != nil {
			t.Fatal(err)
		}
		chain = append(chain, e)
		prev = &chain[len(chain)-1]
	}
	r, err = OpenFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := range chain {
		e, ok, err := r.Next()
		if err != nil || !ok || !e.Same(&chain[i]) || r.Lines() != i+1 {
			t.Fatalf("entry %d: %v %v", i+1, ok, err)
		}
	}
	if _, ok, err := r.Next(); ok || err != nil {
		t.Fatalf("end: %v %v", ok, err)
	}
	_ = r.Close()

	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	for name, c := range map[string]struct {
		data []byte
		want string
	}{
		"bad line":   {bytes.Join([][]byte{lines[0], []byte("{}\n"), lines[1]}, nil), ": line 2: "},
		"incomplete": {bytes.TrimSuffix(data, []byte("\n")), ": line 3 is incomplete (no newline)"},
	} {
		if err := os.WriteFile(p, c.data, 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := OpenFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var last error
		for {
			_, ok, err := r.Next()
			if err != nil || !ok {
				last = err
				break
			}
		}
		_ = r.Close()
		if last == nil || !strings.Contains(last.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, last, c.want)
		}
		if _, err := ReadFile(p); err == nil || err.Error() != last.Error() {
			t.Errorf("%s: ReadFile says %v", name, err)
		}
	}
}
