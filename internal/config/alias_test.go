package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/crypto"
)

// oldNames16 are the variables the binary of 1.6.0 read (#585): every one
// keeps working under this name. A name dropped from the alias table by
// accident fails TestAliasTable.
var oldNames16 = []string{
	"MAIL_ARCHIVE_ALERT_AFTER_FAILURES", "MAIL_ARCHIVE_ALLOWED_HOSTS", "MAIL_ARCHIVE_ARCHIVE_KEY",
	"MAIL_ARCHIVE_ARCHIVE_KEY_FILE", "MAIL_ARCHIVE_ATTEST_INTERVAL", "MAIL_ARCHIVE_ATTEST_KEY_FILE",
	"MAIL_ARCHIVE_COMMAND", "MAIL_ARCHIVE_DATABASE_URL", "MAIL_ARCHIVE_DATA_DIR",
	"MAIL_ARCHIVE_ENCRYPTION_AT_SETUP", "MAIL_ARCHIVE_FILL_MAX_FOLDER_MESSAGES", "MAIL_ARCHIVE_IMAP_IDLE_TIMEOUT",
	"MAIL_ARCHIVE_IMAP_MAX_FOLDERS", "MAIL_ARCHIVE_JOB_WORKERS", "MAIL_ARCHIVE_KEYRING_COPY",
	"MAIL_ARCHIVE_LOG_LEVEL", "MAIL_ARCHIVE_MAIL_FROM", "MAIL_ARCHIVE_MAIL_PASSWORD_FILE",
	"MAIL_ARCHIVE_MAIL_URL", "MAIL_ARCHIVE_MIGRATE_ON_START", "MAIL_ARCHIVE_MIN_FREE_DISK",
	"MAIL_ARCHIVE_NOTIFY_WEBHOOK_AUTHORIZATION", "MAIL_ARCHIVE_NOTIFY_WEBHOOK_DETAIL",
	"MAIL_ARCHIVE_NOTIFY_WEBHOOK_FORMAT", "MAIL_ARCHIVE_NOTIFY_WEBHOOK_URL", "MAIL_ARCHIVE_OPERATOR",
	"MAIL_ARCHIVE_PUBLIC_URL", "MAIL_ARCHIVE_RECONCILE_INTERVAL", "MAIL_ARCHIVE_RECONCILE_MAX_MESSAGES",
	"MAIL_ARCHIVE_REQUIRE_2FA", "MAIL_ARCHIVE_RETENTION_FILE_GRACE", "MAIL_ARCHIVE_SECRET_KEY",
	"MAIL_ARCHIVE_SECRET_KEY_FILE", "MAIL_ARCHIVE_SETUP_TOKEN", "MAIL_ARCHIVE_SETUP_TOKEN_FILE",
	"MAIL_ARCHIVE_SMTP_ALLOWED_NETWORKS", "MAIL_ARCHIVE_SMTP_AUTH", "MAIL_ARCHIVE_SMTP_HOSTNAME",
	"MAIL_ARCHIVE_SMTP_LISTEN", "MAIL_ARCHIVE_SMTP_MAX_CONNS_PER_ADDR", "MAIL_ARCHIVE_SMTP_MAX_SIZE",
	"MAIL_ARCHIVE_SMTP_TLS_CERT", "MAIL_ARCHIVE_SMTP_TLS_KEY", "MAIL_ARCHIVE_STORAGE_QUOTA",
	"MAIL_ARCHIVE_STORAGE_SMTP_OVERFLOW_PERCENT", "MAIL_ARCHIVE_STORAGE_WARN_PERCENT",
	"MAIL_ARCHIVE_SYNC_INTERVAL", "MAIL_ARCHIVE_SYNC_INTERVAL_MIN", "MAIL_ARCHIVE_TRUSTED_PROXIES",
}

// keepiaNames110 are the variables the binary of 1.10.0 read (#585, taken
// from the v1.10.0 source): every one keeps working under this name until
// 2.0 (#164). A name dropped from the alias table by accident fails
// TestAliasTable.
var keepiaNames110 = []string{
	"KEEPIA_ARCHIVE_ALERT_AFTER_FAILURES", "KEEPIA_ARCHIVE_ALLOWED_HOSTS", "KEEPIA_ARCHIVE_ARCHIVE_KEY",
	"KEEPIA_ARCHIVE_ARCHIVE_KEY_FILE", "KEEPIA_ARCHIVE_ATTEST_INTERVAL", "KEEPIA_ARCHIVE_ATTEST_KEY_FILE",
	"KEEPIA_ARCHIVE_COMMAND", "KEEPIA_ARCHIVE_DATABASE_URL", "KEEPIA_ARCHIVE_DATA_DIR",
	"KEEPIA_ARCHIVE_ENCRYPTION_AT_SETUP", "KEEPIA_ARCHIVE_FILL_MAX_FOLDER_MESSAGES",
	"KEEPIA_ARCHIVE_IMAP_IDLE_TIMEOUT", "KEEPIA_ARCHIVE_IMAP_MAX_FOLDERS", "KEEPIA_ARCHIVE_JOB_WORKERS",
	"KEEPIA_ARCHIVE_KEYRING_COPY", "KEEPIA_ARCHIVE_LOG_LEVEL", "KEEPIA_ARCHIVE_MAIL_FROM",
	"KEEPIA_ARCHIVE_MAIL_PASSWORD_FILE", "KEEPIA_ARCHIVE_MAIL_URL", "KEEPIA_ARCHIVE_MIGRATE_ON_START",
	"KEEPIA_ARCHIVE_MIN_FREE_DISK", "KEEPIA_ARCHIVE_NOTIFY_WEBHOOK_AUTHORIZATION",
	"KEEPIA_ARCHIVE_NOTIFY_WEBHOOK_DETAIL", "KEEPIA_ARCHIVE_NOTIFY_WEBHOOK_FORMAT",
	"KEEPIA_ARCHIVE_NOTIFY_WEBHOOK_URL", "KEEPIA_ARCHIVE_OAUTH_GOOGLE_CLIENT_ID",
	"KEEPIA_ARCHIVE_OAUTH_GOOGLE_CLIENT_SECRET", "KEEPIA_ARCHIVE_OAUTH_MICROSOFT_CLIENT_ID",
	"KEEPIA_ARCHIVE_OAUTH_MICROSOFT_CLIENT_SECRET", "KEEPIA_ARCHIVE_OAUTH_MICROSOFT_TENANT",
	"KEEPIA_ARCHIVE_OPERATOR", "KEEPIA_ARCHIVE_PUBLIC_URL", "KEEPIA_ARCHIVE_RECONCILE_INTERVAL",
	"KEEPIA_ARCHIVE_RECONCILE_MAX_MESSAGES", "KEEPIA_ARCHIVE_REQUIRE_2FA",
	"KEEPIA_ARCHIVE_RETENTION_FILE_GRACE", "KEEPIA_ARCHIVE_SECRET_KEY", "KEEPIA_ARCHIVE_SECRET_KEY_FILE",
	"KEEPIA_ARCHIVE_SETUP_TOKEN", "KEEPIA_ARCHIVE_SETUP_TOKEN_FILE", "KEEPIA_ARCHIVE_SMTP_ALLOWED_NETWORKS",
	"KEEPIA_ARCHIVE_SMTP_AUTH", "KEEPIA_ARCHIVE_SMTP_HOSTNAME", "KEEPIA_ARCHIVE_SMTP_LISTEN",
	"KEEPIA_ARCHIVE_SMTP_MAX_CONNS_PER_ADDR", "KEEPIA_ARCHIVE_SMTP_MAX_SIZE",
	"KEEPIA_ARCHIVE_SMTP_MICROSOFT_NETWORKS", "KEEPIA_ARCHIVE_SMTP_TLS_CERT", "KEEPIA_ARCHIVE_SMTP_TLS_KEY",
	"KEEPIA_ARCHIVE_STORAGE_QUOTA", "KEEPIA_ARCHIVE_STORAGE_SMTP_OVERFLOW_PERCENT",
	"KEEPIA_ARCHIVE_STORAGE_WARN_PERCENT", "KEEPIA_ARCHIVE_SYNC_INTERVAL", "KEEPIA_ARCHIVE_SYNC_INTERVAL_MIN",
	"KEEPIA_ARCHIVE_TRUSTED_PROXIES",
}

// clearEnv unsets every variable of the table under all its names for the
// test (empty counts as unset).
func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range AliasedNames() {
		for _, n := range chain(name) {
			t.Setenv(n, "")
		}
	}
}

// TestAliasTable (#585, #164): the table holds every variable under
// ARCHIVUM_, each with the KEEPIA_ARCHIVE_ name of 1.10.0 (all 55 of them)
// and, for exactly the 49 names of 1.6.0, the MAIL_ARCHIVE_ name, newest
// first, all with the same suffix.
func TestAliasTable(t *testing.T) {
	names := AliasedNames()
	if len(names) != 55 || len(keepiaNames110) != 55 || len(oldNames16) != 49 {
		t.Fatalf("%d names in the table, %d in 1.10.0, %d in 1.6.0; want 55, 55, 49", len(names), len(keepiaNames110), len(oldNames16))
	}
	var keepia, mail []string
	for _, name := range names {
		if !strings.HasPrefix(name, EnvPrefix) {
			t.Errorf("%s does not start with %s", name, EnvPrefix)
		}
		suffix := strings.TrimPrefix(name, EnvPrefix)
		olds := OldNames(name)
		if len(olds) == 0 || len(olds) > 2 || olds[0] != KeepiaEnvPrefix+suffix ||
			len(olds) == 2 && olds[1] != OldEnvPrefix+suffix {
			t.Errorf("old names of %s: %q", name, olds)
			continue
		}
		keepia = append(keepia, olds[0])
		if len(olds) == 2 {
			mail = append(mail, olds[1])
		}
	}
	slices.Sort(keepia)
	slices.Sort(mail)
	if !slices.Equal(keepia, keepiaNames110) {
		t.Errorf("KEEPIA_ARCHIVE_ names:\n%q\nwant the names of 1.10.0:\n%q", keepia, keepiaNames110)
	}
	if !slices.Equal(mail, oldNames16) {
		t.Errorf("MAIL_ARCHIVE_ names:\n%q\nwant the names of 1.6.0:\n%q", mail, oldNames16)
	}
	if OldNames("ARCHIVUM_UNKNOWN") != nil || OldNames("PATH") != nil || OldNames("KEEPIA_ARCHIVE_DATA_DIR") != nil {
		t.Error("old names for a variable outside the table")
	}
}

// TestAliasResolution (#585, #164): for every name of the table and each
// of its old names, the five cases. The new name wins; an old name alone
// works and is reported; both equal are reported; both different are
// refused, naming both variables and no value; neither gives "" (the
// caller's default). Empty counts as unset.
func TestAliasResolution(t *testing.T) {
	for _, name := range AliasedNames() {
		for _, old := range OldNames(name) {
			t.Run(name+"/"+old, func(t *testing.T) {
				for _, tc := range []struct {
					desc            string
					newVal, oldVal  string
					want            string
					reported, error bool
				}{
					{"new only", "v-new", "", "v-new", false, false},
					{"old only", "", "v-old", "v-old", true, false},
					{"both equal", "v-same", "v-same", "v-same", true, false},
					{"both different", "v-new", "v-old", "v-new", false, true},
					{"neither", "", "", "", false, false},
				} {
					clearEnv(t)
					t.Setenv(name, tc.newVal)
					t.Setenv(old, tc.oldVal)
					checkResolution(t, tc.desc, name, tc.want, []EnvAlias{{name, old}}, tc.reported, tc.error,
						name+" and its old name "+old+" are both set, to different values: remove "+old)
				}
			})
		}
	}
}

// TestAliasThreeNames (#164): for every name with two old names, the two
// old names against each other and all three together. The newest name
// that is set counts; any older name set to another value is refused,
// named against the one that counts.
func TestAliasThreeNames(t *testing.T) {
	for _, name := range AliasedNames() {
		olds := OldNames(name)
		if len(olds) != 2 {
			continue
		}
		keepia, mail := olds[0], olds[1]
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				desc               string
				newVal, kVal, mVal string
				want               string
				reported           []EnvAlias
				conflict           string
			}{
				{"keepia and mail equal", "", "v", "v", "v", []EnvAlias{{name, keepia}, {name, mail}}, ""},
				{"keepia and mail different", "", "v-k", "v-m", "v-k", []EnvAlias{{name, keepia}},
					keepia + " and its old name " + mail + " are both set, to different values: remove " + mail},
				{"all three equal", "v", "v", "v", "v", []EnvAlias{{name, keepia}, {name, mail}}, ""},
				{"new and mail different", "v-n", "v-n", "v-m", "v-n", []EnvAlias{{name, keepia}},
					name + " and its old name " + mail + " are both set, to different values: remove " + mail},
				{"all three different", "v-n", "v-k", "v-m", "v-n", nil,
					name + " and its old name " + keepia + " are both set, to different values: remove " + keepia + "; " +
						name + " and its old name " + mail + " are both set, to different values: remove " + mail},
				{"new and mail, keepia empty", "v-n", "", "v-n", "v-n", []EnvAlias{{name, mail}}, ""},
			} {
				clearEnv(t)
				t.Setenv(name, tc.newVal)
				t.Setenv(keepia, tc.kVal)
				t.Setenv(mail, tc.mVal)
				if got := Getenv(name); got != tc.want {
					t.Errorf("%s: Getenv = %q, want %q", tc.desc, got, tc.want)
				}
				if got := EnvValue(os.Environ(), name); got != tc.want {
					t.Errorf("%s: EnvValue = %q, want %q", tc.desc, got, tc.want)
				}
				inUse, err := ScanEnv(os.Environ())
				if !slices.Equal(inUse, tc.reported) {
					t.Errorf("%s: reported %v, want %v", tc.desc, inUse, tc.reported)
				}
				if tc.conflict == "" {
					if err != nil {
						t.Errorf("%s: %v", tc.desc, err)
					}
					continue
				}
				var conflict *EnvConflictError
				if !errors.As(err, &conflict) || err.Error() != tc.conflict {
					t.Errorf("%s: error %v, want %s", tc.desc, err, tc.conflict)
				}
				if err != nil && strings.Contains(err.Error(), "v-") {
					t.Errorf("%s: the message shows a value: %q", tc.desc, err)
				}
			}
		})
	}
}

// checkResolution checks Getenv, EnvValue and ScanEnv for name in the
// process environment.
func checkResolution(t *testing.T, desc, name, want string, pair []EnvAlias, reported, isError bool, message string) {
	t.Helper()
	if got := Getenv(name); got != want {
		t.Errorf("%s: Getenv = %q, want %q", desc, got, want)
	}
	if got := EnvValue(os.Environ(), name); got != want {
		t.Errorf("%s: EnvValue = %q, want %q", desc, got, want)
	}
	inUse, err := ScanEnv(os.Environ())
	if got := slices.Equal(inUse, pair); got != reported || len(inUse) > 1 {
		t.Errorf("%s: reported %v", desc, inUse)
	}
	var conflict *EnvConflictError
	if errors.As(err, &conflict) != isError {
		t.Fatalf("%s: error %v", desc, err)
	}
	if isError {
		msg := err.Error()
		if msg != message {
			t.Errorf("%s: message %q, want %q", desc, msg, message)
		}
		if strings.Contains(msg, "v-") {
			t.Errorf("%s: the message shows a value: %q", desc, msg)
		}
	}
}

// TestScanEnv (#585, #164): the old names in use come sorted, several
// conflicts are named together, a name held twice counts with its first
// value (as for os.Getenv), and other variables are ignored.
func TestScanEnv(t *testing.T) {
	inUse, err := ScanEnv([]string{
		"MAIL_ARCHIVE_SYNC_INTERVAL=2h", "MAIL_ARCHIVE_DATA_DIR=/srv", "ARCHIVUM_DATA_DIR=/srv",
		"KEEPIA_ARCHIVE_PUBLIC_URL=https://a", "KEEPIA_ARCHIVE_OAUTH_GOOGLE_CLIENT_ID=id",
		"MAIL_ARCHIVE_BENCH=1", "MAIL_ARCHIVE_UNKNOWN=x", "KEEPIA_ARCHIVE_UNKNOWN=x", "PATH=/bin", "NOEQUALS",
		"MAIL_ARCHIVE_LOG_LEVEL=", "KEEPIA_ARCHIVE_LOG_LEVEL=", "ARCHIVUM_LOG_LEVEL=debug",
	})
	want := []EnvAlias{
		{EnvOAuthGoogleClientID, "KEEPIA_ARCHIVE_OAUTH_GOOGLE_CLIENT_ID"}, {EnvPublicURL, "KEEPIA_ARCHIVE_PUBLIC_URL"},
		{EnvDataDir, "MAIL_ARCHIVE_DATA_DIR"}, {EnvSyncInterval, "MAIL_ARCHIVE_SYNC_INTERVAL"},
	}
	if err != nil || !slices.Equal(inUse, want) {
		t.Errorf("got %v %v, want %v", inUse, err, want)
	}
	// The first of two values counts: equal to the new name, no conflict.
	if _, err := ScanEnv([]string{"MAIL_ARCHIVE_DATA_DIR=/a", "MAIL_ARCHIVE_DATA_DIR=/b", "ARCHIVUM_DATA_DIR=/a"}); err != nil {
		t.Errorf("first value: %v", err)
	}
	_, err = ScanEnv([]string{"MAIL_ARCHIVE_SECRET_KEY=a", "ARCHIVUM_SECRET_KEY=b",
		"KEEPIA_ARCHIVE_DATA_DIR=/a", "ARCHIVUM_DATA_DIR=/b", "MAIL_ARCHIVE_SYNC_INTERVAL=2h"})
	if err == nil || err.Error() != "ARCHIVUM_DATA_DIR and its old name KEEPIA_ARCHIVE_DATA_DIR are both set, to different values: remove KEEPIA_ARCHIVE_DATA_DIR; "+
		"ARCHIVUM_SECRET_KEY and its old name MAIL_ARCHIVE_SECRET_KEY are both set, to different values: remove MAIL_ARCHIVE_SECRET_KEY" {
		t.Errorf("two conflicts: %v", err)
	}
	if got := DeprecationWarning(want[2:]); got != "old environment variable names in use: MAIL_ARCHIVE_DATA_DIR (now ARCHIVUM_DATA_DIR), "+
		"MAIL_ARCHIVE_SYNC_INTERVAL (now ARCHIVUM_SYNC_INTERVAL); rename them to the new names. "+
		"The old names keep working in 1.x and will be removed in a later major release" {
		t.Errorf("warning: %q", got)
	}
	if got := DeprecationWarning(want[:1]); got != "old environment variable names in use: KEEPIA_ARCHIVE_OAUTH_GOOGLE_CLIENT_ID (now ARCHIVUM_OAUTH_GOOGLE_CLIENT_ID); "+
		"rename them to the new names. The old names keep working in 1.x and will be removed in a later major release" {
		t.Errorf("warning: %q", got)
	}
}

// TestLoadOldNames (#585, #164): a configuration with only the old names of
// one generation (as an unchanged .env of 1.6 or of 1.10) loads as with the
// new ones, also the variables
// read through ParseIMAPLimits and ParseStorage; both names set to
// different values are refused by Load.
func TestLoadOldNames(t *testing.T) {
	for _, prefix := range []string{KeepiaEnvPrefix, OldEnvPrefix} {
		t.Run(prefix, func(t *testing.T) {
			clearEnv(t)
			dir := t.TempDir()
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			for name, value := range map[string]string{
				prefix + "DATABASE_URL": "postgres://x/y", prefix + "DATA_DIR": dir,
				prefix + "SYNC_INTERVAL": "2h", prefix + "IMAP_MAX_FOLDERS": "500",
				prefix + "STORAGE_QUOTA": "10G", prefix + "SECRET_KEY": key,
				prefix + "LOG_LEVEL": "debug", prefix + "ENCRYPTION_AT_SETUP": "off",
			} {
				t.Setenv(name, value)
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DatabaseURL != "postgres://x/y" || cfg.DataDir != dir || cfg.SyncInterval != 2*time.Hour ||
				cfg.IMAP.MaxFolders != 500 || cfg.Storage.Quota != 10<<30 || cfg.SecretKeySource != EnvSecretKey ||
				cfg.LogLevel != "debug" || DataDirFromEnv() != dir {
				t.Errorf("old names: %+v", cfg)
			}
			// The new name next to an equal old one: the same.
			t.Setenv(EnvSyncInterval, "2h")
			if cfg, err = Load(); err != nil || cfg.SyncInterval != 2*time.Hour {
				t.Errorf("both equal: %v %v", cfg, err)
			}
			// Different: refused, whichever variable Load reads.
			t.Setenv(EnvSyncInterval, "3h")
			var conflict *EnvConflictError
			if _, err := Load(); !errors.As(err, &conflict) || len(conflict.Conflicts) != 1 || conflict.Conflicts[0].Name != EnvSyncInterval {
				t.Errorf("both different: %v", err)
			}
		})
	}
}

// TestFilePairsAcrossNames (#585, #164): each name of a "value or file" pair is
// resolved on its own, then the "not both" rule applies as before: the
// old value with the new file (and the reverse) is refused like both old
// names together.
func TestFilePairsAcrossNames(t *testing.T) {
	keyDir := t.TempDir()
	keyFile := filepath.Join(keyDir, "key")
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte(key), 0o400); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ value, file string }{
		{"MAIL_ARCHIVE_SECRET_KEY", EnvSecretKeyFile},
		{EnvSecretKey, "MAIL_ARCHIVE_SECRET_KEY_FILE"},
		{"MAIL_ARCHIVE_SECRET_KEY", "MAIL_ARCHIVE_SECRET_KEY_FILE"},
		{"KEEPIA_ARCHIVE_SECRET_KEY", "MAIL_ARCHIVE_SECRET_KEY_FILE"},
		{EnvSecretKey, "KEEPIA_ARCHIVE_SECRET_KEY_FILE"},
	} {
		clearEnv(t)
		t.Setenv(EnvDataDir, t.TempDir())
		t.Setenv(tc.value, key)
		t.Setenv(tc.file, keyFile)
		var keyErr *SecretKeyError
		if _, _, err := SecretKeyFromEnv(); !errors.As(err, &keyErr) || !strings.Contains(err.Error(), "both "+EnvSecretKeyFile+" and "+EnvSecretKey) {
			t.Errorf("%s with %s: %v", tc.value, tc.file, err)
		}
	}
	// The old file name alone works.
	clearEnv(t)
	t.Setenv(EnvDataDir, t.TempDir())
	t.Setenv("MAIL_ARCHIVE_SECRET_KEY_FILE", keyFile)
	if got, source, err := SecretKeyFromEnv(); err != nil || len(got) != 32 || source != "file "+keyFile {
		t.Errorf("old file name: %v %q", err, source)
	}

	for _, tc := range []struct{ value, file string }{
		{"MAIL_ARCHIVE_ARCHIVE_KEY", EnvArchiveKeyFile},
		{EnvArchiveKey, "MAIL_ARCHIVE_ARCHIVE_KEY_FILE"},
	} {
		clearEnv(t)
		t.Setenv(EnvDataDir, t.TempDir())
		t.Setenv(tc.value, key)
		t.Setenv(tc.file, keyFile)
		if _, _, err := ArchiveKeyFromEnv(); err == nil || !strings.Contains(err.Error(), EnvArchiveKeyFile) || !strings.Contains(err.Error(), EnvArchiveKey) {
			t.Errorf("%s with %s: %v", tc.value, tc.file, err)
		}
	}
}

// TestDefaultDataDir (#585): without the variable the data directory is
// ./data, or what main set from the build (/data in the image).
func TestDefaultDataDir(t *testing.T) {
	clearEnv(t)
	t.Cleanup(func() { defaultDataDir = "./data" })
	if got := DataDirFromEnv(); got != "./data" {
		t.Errorf("default %q", got)
	}
	SetDefaultDataDir("")
	if got := DataDirFromEnv(); got != "./data" {
		t.Errorf("empty build value: %q", got)
	}
	SetDefaultDataDir("/data")
	if got := DataDirFromEnv(); got != "/data" {
		t.Errorf("build value: %q", got)
	}
	t.Setenv("MAIL_ARCHIVE_DATA_DIR", "/srv/old")
	if got := DataDirFromEnv(); got != "/srv/old" {
		t.Errorf("old name: %q", got)
	}
	t.Setenv("KEEPIA_ARCHIVE_DATA_DIR", "/srv/keepia")
	t.Setenv("MAIL_ARCHIVE_DATA_DIR", "")
	if got := DataDirFromEnv(); got != "/srv/keepia" {
		t.Errorf("keepia name: %q", got)
	}
	t.Setenv(EnvDataDir, "/srv/new")
	t.Setenv("MAIL_ARCHIVE_DATA_DIR", "")
	if got := DataDirFromEnv(); got != "/srv/new" {
		t.Errorf("new name: %q", got)
	}
}

// directRead matches a read of the environment that would bypass the
// alias table: os.Getenv or os.LookupEnv of a name of the table, as a
// constant of this package (directReadHere inside it) or a literal.
var (
	directRead     = regexp.MustCompile(`os\.(Getenv|LookupEnv)\((config\.Env[A-Z]\w*|envKeyringCopy|"(ARCHIVUM|KEEPIA_ARCHIVE|MAIL_ARCHIVE)_)`)
	directReadHere = regexp.MustCompile(`os\.(Getenv|LookupEnv)\(Env[A-Z]\w*`)
)

// TestNoDirectEnvRead (#585): no code of the module reads a variable of
// the table without Getenv, so the old names work everywhere. Tests may
// (they set what they read).
func TestNoDirectEnvRead(t *testing.T) {
	root := filepath.Join("..", "..")
	var found []string
	for _, dir := range []string{"cmd", "internal", "tools"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			data, err := os.ReadFile(path) //nolint:gosec // a file of this repository
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(data), "\n") {
				if directRead.MatchString(line) || dir == "internal" && filepath.Base(filepath.Dir(path)) == "config" && directReadHere.MatchString(line) {
					found = append(found, path+":"+strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(found) > 0 {
		t.Errorf("read without config.Getenv:\n%s", strings.Join(found, "\n"))
	}
}
