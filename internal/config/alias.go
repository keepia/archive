package config

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// Since 1.11.0 every variable the binary reads is named ARCHIVUM_* (#164).
// Its two earlier names, with the same suffix, still work as aliases until
// 2.0: KEEPIA_ARCHIVE_* (1.7 to 1.10, #585) for every variable, and
// MAIL_ARCHIVE_* (until 1.6) for the variables 1.6 already read. Read
// through Getenv, the newest name that is set wins (ARCHIVUM_ before
// KEEPIA_ARCHIVE_ before MAIL_ARCHIVE_), an empty value counts as unset,
// and ScanEnv refuses any two names of one variable set to different values
// and reports the old names in use for the deprecation warning.
const (
	// EnvPrefix starts the name of every variable the binary reads.
	EnvPrefix = "ARCHIVUM_"
	// KeepiaEnvPrefix starts the names of 1.7 to 1.10, still read as
	// aliases until 2.0.
	KeepiaEnvPrefix = "KEEPIA_ARCHIVE_"
	// OldEnvPrefix starts the names until 1.6, still read as aliases until
	// 2.0.
	OldEnvPrefix = "MAIL_ARCHIVE_"
)

// EnvPrefixes are the prefixes of all names a variable of the binary has
// had, newest first.
var EnvPrefixes = []string{EnvPrefix, KeepiaEnvPrefix, OldEnvPrefix}

// HasEnvPrefix reports whether name starts with one of EnvPrefixes.
func HasEnvPrefix(name string) bool {
	for _, p := range EnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// The variables the wrapper sets for a command.
const (
	// EnvCommand is how the user invokes the CLI, for copy-paste hints:
	// the wrapper sets it to its own name (WrapperName).
	EnvCommand = "ARCHIVUM_COMMAND"
	// EnvKeyringCopy is the keyring copy next to a dump (base64), which
	// the wrapper passes to seal-stream, unseal-stream and restore-dump
	// --hold. It carries key material.
	EnvKeyringCopy = "ARCHIVUM_KEYRING_COPY"
)

// aliased lists the variables that had a name under all three prefixes:
// the variables 1.6 read. Each is read through Getenv and checked by
// ScanEnv.
var aliased = []string{
	EnvDatabaseURL, EnvDataDir, EnvSecretKey, EnvSecretKeyFile, EnvLogLevel,
	EnvAllowedHosts, EnvSyncInterval, EnvSyncIntervalMin, EnvRequire2FA,
	EnvReconcileInterval, EnvPublicURL, EnvAlertAfterFailures,
	EnvNotifyWebhookURL, EnvNotifyWebhookFormat, EnvNotifyWebhookAuthorization,
	EnvNotifyWebhookDetail,
	EnvSMTPListen, EnvSMTPAllowedNetworks, EnvSMTPMaxSize, EnvSMTPTLSCert,
	EnvSMTPTLSKey, EnvSMTPHostname, EnvSMTPAuth, EnvSMTPMaxConnsPerAddr,
	EnvTrustedProxies, EnvOperator, EnvAttestKeyFile, EnvAttestInterval,
	EnvRetentionFileGrace, EnvJobWorkers, EnvArchiveKeyFile, EnvArchiveKey,
	EnvFillMaxFolderMessages, EnvReconcileMaxMessages, EnvIMAPMaxFolders,
	EnvIMAPIdleTimeout, EnvMigrateOnStart,
	EnvMailURL, EnvMailPasswordFile, EnvMailFrom,
	EnvSetupTokenFile, EnvSetupToken, EnvEncryptionAtSetup,
	EnvStorageQuota, EnvStorageWarnPercent, EnvStorageSMTPOverflowPercent, EnvMinFreeDisk,
	EnvCommand, EnvKeyringCopy,
}

// keepiaOnly lists the variables added in 1.7 to 1.10: they had a
// KEEPIA_ARCHIVE_ name, never a MAIL_ARCHIVE_ one.
var keepiaOnly = []string{
	EnvOAuthMicrosoftClientID, EnvOAuthMicrosoftClientSecret, EnvOAuthMicrosoftTenant,
	EnvOAuthGoogleClientID, EnvOAuthGoogleClientSecret,
	EnvSMTPMicrosoftNetworks,
}

// oldNames maps each name of aliased and keepiaOnly to its old names,
// newest first.
var oldNames = func() map[string][]string {
	m := make(map[string][]string, len(aliased)+len(keepiaOnly))
	for _, name := range aliased {
		suffix := strings.TrimPrefix(name, EnvPrefix)
		m[name] = []string{KeepiaEnvPrefix + suffix, OldEnvPrefix + suffix}
	}
	for _, name := range keepiaOnly {
		m[name] = []string{KeepiaEnvPrefix + strings.TrimPrefix(name, EnvPrefix)}
	}
	return m
}()

// AliasedNames returns the variables that have an old name, sorted.
func AliasedNames() []string {
	names := slices.Concat(aliased, keepiaOnly)
	slices.Sort(names)
	return names
}

// OldNames returns the old names of the variable name, newest first, or nil
// when it has none.
func OldNames(name string) []string { return slices.Clone(oldNames[name]) }

// chain is name followed by its old names, newest first.
func chain(name string) []string {
	return append([]string{name}, oldNames[name]...)
}

// Getenv returns the value of the variable name; when that is unset or
// empty, the value of its newest old name that is set. A conflict (two
// names set to different values) is refused by ScanEnv before any command
// runs, and by Load; here the newest name wins.
func Getenv(name string) string {
	for _, n := range chain(name) {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// EnvAlias is an old variable name that is set, with its new name. In an
// EnvConflictError, Name is the name whose value counts (the newest one
// set) and Old an older name set to another value.
type EnvAlias struct {
	Name, Old string
}

// EnvConflictError is a variable set under two names to different
// values. It names the variables, never their values.
type EnvConflictError struct {
	Conflicts []EnvAlias
}

func (e *EnvConflictError) Error() string {
	parts := make([]string, len(e.Conflicts))
	for i, c := range e.Conflicts {
		parts[i] = fmt.Sprintf("%s and its old name %s are both set, to different values: remove %s", c.Name, c.Old, c.Old)
	}
	return strings.Join(parts, "; ")
}

// ScanEnv checks environ (NAME=value, as os.Environ returns it; of a name
// held twice the first counts, as for os.Getenv) against the aliases. It
// returns the old names that are set (not empty), sorted, each with the
// new name, and an *EnvConflictError when a variable is set under two of
// its names to different values: each older name whose value differs from
// the one that counts.
func ScanEnv(environ []string) (inUse []EnvAlias, err error) {
	env := envMap(environ)
	var conflicts []EnvAlias
	for _, name := range AliasedNames() {
		effective, value := "", ""
		for _, n := range chain(name) {
			v := env[n]
			if v == "" {
				continue
			}
			if effective == "" {
				effective, value = n, v
				if n != name {
					inUse = append(inUse, EnvAlias{Name: name, Old: n})
				}
				continue
			}
			if v != value {
				conflicts = append(conflicts, EnvAlias{Name: effective, Old: n})
				continue
			}
			inUse = append(inUse, EnvAlias{Name: name, Old: n})
		}
	}
	slices.SortFunc(inUse, func(a, b EnvAlias) int { return strings.Compare(a.Old, b.Old) })
	if conflicts != nil {
		return inUse, &EnvConflictError{Conflicts: conflicts}
	}
	return inUse, nil
}

// EnvValue is Getenv on environ instead of the process environment.
func EnvValue(environ []string, name string) string {
	env := envMap(environ)
	for _, n := range chain(name) {
		if v := env[n]; v != "" {
			return v
		}
	}
	return ""
}

// envMap maps the names of environ to their values; of a name held twice
// the first counts, as for os.Getenv.
func envMap(environ []string) map[string]string {
	env := make(map[string]string, len(environ))
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, seen := env[name]; !seen {
			env[name] = value
		}
	}
	return env
}

// DeprecationWarning is the text of the warning about old names in use:
// each old name with its new one. It names no value.
func DeprecationWarning(inUse []EnvAlias) string {
	parts := make([]string, len(inUse))
	for i, a := range inUse {
		parts[i] = a.Old + " (now " + a.Name + ")"
	}
	return "old environment variable names in use: " + strings.Join(parts, ", ") +
		"; rename them to the new names. The old names keep working in 1.x and will be removed in a later major release"
}
