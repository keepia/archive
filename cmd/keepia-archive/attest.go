package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/config"
)

func newAttestCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attest",
		Short: "Write a signed attestation over the archived messages now",
		Long: `Write an attestation now: it covers the messages archived since the
previous one, is chained to it and signed with the key in
` + config.EnvAttestKeyFile + ` (default <data dir>/attest/signing.key). It is
stored in the database and appended to <data dir>/attest/attestations.jsonl,
with a leaves file listing what it covers in <data dir>/attest/leaves/.

The web server writes one every ` + config.EnvAttestInterval + ` (default 24h).
Create the key once with "attest keygen". If the attestation file and the
database disagree, nothing is written and the command fails.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			key, err := loadAttestKey(a.cfg)
			if err != nil {
				return err
			}
			res, err := archive.Attest(cmd.Context(), a.store, a.cfg.AttestDir(), key)
			out := cmd.OutOrStdout()
			if res.CaughtUp > 0 {
				fmt.Fprintf(out, "copied %d attestation(s) from the database to the file\n", res.CaughtUp)
			}
			if err != nil {
				return err
			}
			e := res.Entry
			fmt.Fprintf(out, "attestation #%d: %d new message(s), %d deletion(s), %d message(s) in total\n",
				e.Seq, e.MessagesCount, e.DeletionsCount, e.Total)
			fmt.Fprintf(out, "leaves %s\nhash   %s\n", e.Leaves, e.Hash)
			return nil
		},
	}
	cmd.AddCommand(newAttestKeygenCmd(), newAttestPublicKeyCmd(), newAttestCheckCmd())
	return cmd
}

// loadAttestKey loads the signing keys, with a hint when there are none.
func loadAttestKey(cfg *config.Config) (*attest.Signer, error) {
	key, err := attest.LoadSigner(cfg.AttestKeyFile, cfg.AttestDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no attestation key at %s; create one with `%s attest keygen`", cfg.AttestKeyFile, commandName())
	}
	return key, err
}

func newAttestKeygenCmd() *cobra.Command {
	var rotate bool
	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Create the keys that sign attestations",
		Long: `Create the key set that signs attestations: an Ed25519 key and an
ML-DSA-65 (post-quantum) key, both in ` + config.EnvAttestKeyFile + `
(default <data dir>/attest/signing.key, mode 0600), and their public keys in
<data dir>/attest/signing.pub. Refuses if a key exists.

Copy signing.pub off the host (password manager, printout, your auditor),
the whole file: an attestation is only worth as much as the copy of the
keys that an attacker on the host cannot change.

--rotate replaces the key set: the current one (Ed25519 only, or Ed25519
with ML-DSA-65) moves to <data dir>/attest/retired-keys.pem, where it stays
trusted for older attestations, and a new Ed25519 + ML-DSA-65 set replaces
it. Use it when a key was lost or may be known to others, and once to move
an Ed25519-only key to post-quantum signatures; then run attest, and copy
the new signing.pub off the host.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			var set attest.KeySet
			if rotate {
				var retired attest.KeySet
				set, retired, err = attest.Rotate(cfg.AttestKeyFile, cfg.AttestDir())
				if err != nil {
					return err
				}
				kind := "Ed25519 only"
				if retired.Hybrid() {
					kind = "Ed25519 + ML-DSA-65"
				}
				fmt.Fprintf(out, "retired key set (%s, still trusted for older attestations):\n", kind)
				printKeySet(out, retired)
				fmt.Fprintln(out)
			} else if set, err = attest.Keygen(cfg.AttestKeyFile, cfg.AttestDir()); err != nil {
				return err
			}
			fmt.Fprintf(out, "created %s (Ed25519 + ML-DSA-65)\n", cfg.AttestKeyFile)
			printKeySet(out, set)
			fmt.Fprintln(out)
			pub := filepath.Join(cfg.AttestDir(), attest.PublicKeyFile)
			if rotate {
				fmt.Fprintf(out, "Run `%s attest` now: its post-quantum signatures then cover every attestation before it.\n", commandName())
			}
			fmt.Fprintf(out, "Copy %s off this host, the whole file (both keys), for example into a password manager.\n", pub)
			return nil
		},
	}
	cmd.Flags().BoolVar(&rotate, "rotate", false, "replace an existing key set; the old public keys stay trusted")
	return cmd
}

// printKeySet prints the raw public keys of a set, base64 as in
// attestations.
func printKeySet(out io.Writer, s attest.KeySet) {
	fmt.Fprintf(out, "Ed25519 public key   %s\n", s.EdKey())
	if s.Hybrid() {
		fmt.Fprintf(out, "ML-DSA-65 public key %s\n", s.PQKey())
	}
}

// ed25519OnlyHint is what status, public-key and serve say while the key
// set has no ML-DSA-65 key.
func ed25519OnlyHint() string {
	return "Ed25519 only; run " + commandName() + " attest keygen --rotate for post-quantum signatures"
}

func newAttestPublicKeyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "public-key",
		Short: "Print the public keys that attestations are verified with",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			path := filepath.Join(cfg.AttestDir(), attest.PublicKeyFile)
			set, err := attest.LoadKeySet(path)
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("no public key at %s; create a key with `%s attest keygen`", path, commandName())
			}
			if err != nil {
				return err
			}
			pemData, err := attest.MarshalKeySet(set)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprint(out, string(pemData))
			fmt.Fprintf(out, "raw Ed25519 (base64, as in attestations): %s\n", set.EdKey())
			if set.Hybrid() {
				fmt.Fprintf(out, "raw ML-DSA-65 (base64, as in attestations): %s\n", set.PQKey())
			} else {
				fmt.Fprintf(out, "note: %s\n", ed25519OnlyHint())
			}
			return nil
		},
	}
}

// startAttester starts the attestation schedule of serve and returns a
// function that stops it. A missing or unusable key turns it off with a log
// line; serve still starts.
func startAttester(ctx context.Context, a *app, log *slog.Logger) (stop func()) {
	key, err := attest.LoadSigner(a.cfg.AttestKeyFile, a.cfg.AttestDir())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		n, cerr := a.store.CountAttestations(ctx)
		if cerr == nil && n > 0 {
			log.Error("attestations off: the signing key is missing, but attestations exist (was the key lost or moved?)",
				"key_file", a.cfg.AttestKeyFile, "attestations", n, "command", commandName()+" attest keygen --rotate")
		} else {
			log.Warn("attestations off", "reason", "no signing key", "key_file", a.cfg.AttestKeyFile,
				"command", commandName()+" attest keygen")
		}
		return func() {}
	case err != nil:
		log.Error("attestations off: the signing key cannot be used", "err", err)
		return func() {}
	case a.cfg.AttestInterval == 0:
		log.Info("attestation schedule off", "reason", config.EnvAttestInterval+" is 0")
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	at := &archive.Attester{Store: a.store, Dir: a.cfg.AttestDir(), KeyFile: a.cfg.AttestKeyFile, Interval: a.cfg.AttestInterval, Logger: log}
	go func() {
		at.Run(ctx)
		close(done)
	}()
	set := key.Set()
	log.Info("attestations on", "interval", a.cfg.AttestInterval, "public_key", set.EdKey(), "post_quantum", set.Hybrid())
	if !set.Hybrid() {
		log.Warn("attestation keys: " + ed25519OnlyHint())
	}
	return func() {
		cancel()
		<-done
	}
}

// loadPublicKeys reads the key sets of --public-key: PEM files with one or
// more key sets each (an Ed25519 key, optionally followed by its ML-DSA-65
// partner). Conflicting sets are an error. None given returns nil
// (signing.pub and the retired keys are trusted then).
func loadPublicKeys(files []string) (attest.Keys, error) {
	if len(files) == 0 {
		return nil, nil
	}
	keys := attest.Keys{}
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // given by the operator
		if err != nil {
			return nil, err
		}
		sets, err := attest.ParsePublicKeys(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		for _, set := range sets {
			if err := keys.Add(set); err != nil {
				return nil, fmt.Errorf("%s: %w", f, err)
			}
		}
	}
	return keys, nil
}

// attestKeyExists reports whether the signing key file exists. Reading it
// is not needed, so verify and status work without access to it.
func attestKeyExists(cfg *config.Config) bool {
	_, err := os.Stat(cfg.AttestKeyFile)
	return err == nil
}

// attestCheckOptions are the options of the attestation check in verify
// and attest check.
func attestCheckOptions(cfg *config.Config, publicKeys []string, file string) (*archive.AttestCheckOptions, error) {
	keys, err := loadPublicKeys(publicKeys)
	if err != nil {
		return nil, err
	}
	return &archive.AttestCheckOptions{
		Dir: cfg.AttestDir(), PublicKeys: keys, File: file,
		KeyExists: attestKeyExists(cfg), Interval: cfg.AttestInterval,
	}, nil
}

// attestStatus is the attestation line of status. While the key set in
// signing.pub has no ML-DSA-65 key, it adds ed25519OnlyHint.
func attestStatus(ctx context.Context, a *app, now time.Time) (string, error) {
	last, err := a.store.LastAttestationSummary(ctx)
	if err != nil {
		return "", err
	}
	key := attestKeyExists(a.cfg)
	var line string
	switch {
	case last == nil && !key:
		return fmt.Sprintf("attestations: off (no key at %s; run %s attest keygen)", a.cfg.AttestKeyFile, commandName()), nil
	case last == nil:
		line = "attestations: none yet (the web server writes the first one; or run " + commandName() + " attest)"
	case !key:
		return fmt.Sprintf("attestations: off since #%d at %s (the key at %s is missing; run %s attest keygen --rotate)",
			last.Seq, last.Time.Local().Format("2006-01-02 15:04"), a.cfg.AttestKeyFile, commandName()), nil
	case a.cfg.AttestInterval > 0 && now.Sub(last.Time) > 2*a.cfg.AttestInterval:
		line = fmt.Sprintf("attestations: overdue (last #%d at %s; one is due every %s)",
			last.Seq, last.Time.Local().Format("2006-01-02 15:04"), a.cfg.AttestInterval)
	default:
		line = fmt.Sprintf("attestations: #%d at %s, %d messages", last.Seq, last.Time.Local().Format("2006-01-02 15:04"), last.Total)
	}
	set, err := attest.LoadKeySet(filepath.Join(a.cfg.AttestDir(), attest.PublicKeyFile))
	if err == nil && !set.Hybrid() {
		line += "; " + ed25519OnlyHint()
	}
	return line, nil
}

func newAttestCheckCmd() *cobra.Command {
	var publicKeys []string
	var file string
	var offline bool
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Check the attestations only, without reading message files",
		Long: `Check the tamper-evidence chain: the attestations in the database, their
signatures and keys, the attestation file against the database, and every
attestation against today's database. This is the attestation part of
verify; it reads no message files and is fast.

--public-key trusts only the keys in the given PEM files (repeatable), for
example the copy of signing.pub kept off this host; pass the retired keys
too if the chain was rotated. Without it, <data dir>/attest/signing.pub and
retired-keys.pem are trusted.

--file compares another copy of attestations.jsonl, for example the one kept
off this host, with the database: it must be a prefix of the database chain.

--offline needs no database: it checks the chain, signatures and totals of
--file (default <data dir>/attest/attestations.jsonl), and every leaves file
in the leaves/ directory next to it against its signed digest.

Exit codes: 0 nothing found, 1 findings, 2 the check is incomplete (no
trusted key, or another error).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			var code int
			var err error
			if offline {
				code, err = runAttestCheckOffline(publicKeys, file, out)
			} else {
				code, err = runAttestCheck(cmd.Context(), publicKeys, file, out)
			}
			if err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "error:", err)
				return &exitError{msg: err.Error(), code: exitIncomplete}
			}
			if code != 0 {
				return &exitError{msg: "attest check found problems", code: code}
			}
			return nil
		},
	}
	cmd.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		fmt.Fprintln(c.ErrOrStderr(), "error:", err)
		return &exitError{msg: err.Error(), code: exitIncomplete}
	})
	cmd.Flags().StringArrayVar(&publicKeys, "public-key", nil, "trust only the public keys in this PEM file (repeatable)")
	cmd.Flags().StringVar(&file, "file", "", "an attestation file to compare with the database, such as an off-host copy")
	cmd.Flags().BoolVar(&offline, "offline", false, "check --file and its leaves alone, without the database")
	return cmd
}

func runAttestCheck(ctx context.Context, publicKeys []string, file string, out io.Writer) (int, error) {
	a, err := openApp(ctx)
	if err != nil {
		return 0, err
	}
	defer a.close()
	opts, err := attestCheckOptions(a.cfg, publicKeys, file)
	if err != nil {
		return 0, err
	}
	opts.Copy = file != ""
	opts.OnFinding = func(f archive.Finding) { fmt.Fprintln(out, formatFinding(f)) }
	res, err := archive.CheckAttestations(ctx, a.store, *opts)
	if err != nil {
		return 0, err
	}
	for _, n := range res.Notes {
		fmt.Fprintln(out, "note:", n)
	}
	fmt.Fprintf(out, "checked %d attestation(s): %s\n", res.Attestations, findingCounts(res.Findings))
	switch {
	case res.Unchecked:
		return exitIncomplete, nil
	case res.Problems() > 0:
		return exitFindings, nil
	}
	return 0, nil
}

func runAttestCheckOffline(publicKeys []string, file string, out io.Writer) (int, error) {
	if file == "" {
		cfg, err := config.Load()
		if err != nil {
			return 0, err
		}
		file = filepath.Join(cfg.AttestDir(), attest.ChainFile)
	}
	dir := filepath.Dir(file)
	trusted, err := loadPublicKeys(publicKeys)
	if err != nil {
		return 0, err
	}
	if trusted == nil {
		if trusted, err = attest.LoadTrusted(dir); err != nil {
			return 0, err
		}
	}
	if len(trusted) == 0 {
		return 0, fmt.Errorf("no trusted public key: %s is missing; pass --public-key", filepath.Join(dir, attest.PublicKeyFile))
	}
	res, err := archive.CheckAttestFile(file, dir, trusted)
	if err != nil {
		return 0, err
	}
	for _, p := range res.Problems {
		fmt.Fprintf(out, "%-10s %s (%s)\n", archive.FindingChain, file, p)
	}
	for _, seq := range res.KeyChanges {
		fmt.Fprintf(out, "note: attestation #%d is signed with a new key (key rotation)\n", seq)
	}
	for _, n := range res.Notes {
		fmt.Fprintln(out, "note:", n)
	}
	if len(res.Problems) > 0 {
		fmt.Fprintf(out, "checked %d attestation(s) offline: %d problem(s)\n", res.Attestations, len(res.Problems))
		return exitFindings, nil
	}
	fmt.Fprintf(out, "checked %d attestation(s) offline: no problems\n", res.Attestations)
	return 0, nil
}
