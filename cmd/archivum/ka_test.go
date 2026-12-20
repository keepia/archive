package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/pklnx/archivum/internal/testwait"
)

// runScript runs the repository's script (archivum, or ka or ma, its old
// names) with a docker that only
// logs its arguments and exits with MA_TEST_DOCKER_EXIT (default 0), and
// returns the exit code, stdout, stderr, the docker calls and their
// arguments, one "arg=..." per argument. NODE_AUTH_TOKEN is a dummy, so that
// ./archivum in this source tree skips its image build without the token
// (scripts/ka-token-test.sh tests that) and makes the calls the tests expect;
// with MA_TEST_NO_TOKEN set it is empty, whatever the caller's environment.
func runScript(t *testing.T, script string, args ...string) (code int, stdout, stderr string, calls, dockerArgs []string) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	path, err := filepath.Abs("../../" + script)
	if err != nil {
		t.Fatal(err)
	}
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "docker.log")
	// Each argument on a line of its own, so that the test sees how
	// arguments with spaces arrive. The holder's call also logs the keyring
	// copy ./archivum passes to it; with MA_TEST_HOLDER_READY set, it says "ready"
	// and reads to the end of its input, so that the restore runs.
	// `compose config` names the project MA_TEST_PROJECT (none when
	// empty) and the image MA_TEST_IMAGE (none when empty), `ps` lists the projects in MA_TEST_RUNNING, and the postgres
	// container's printenv gives MA_TEST_PG_USER and MA_TEST_PG_DB
	// (default mailarchive, as an installation from before 1.7 has them).
	shim := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\n" +
		"for a in \"$@\"; do printf 'arg=%s\\n' \"$a\" >> '" + log + ".args'; done\n" +
		"case \"$*\" in *' --hold '*) printf 'keyring-copy=%s\\n' \"${ARCHIVUM_KEYRING_COPY:-}\" >> '" + log + "'\n" +
		"  if [ -n \"${MA_TEST_HOLDER_READY:-}\" ]; then echo ready; cat >/dev/null; fi ;;\n" +
		"'compose config') [ -z \"${MA_TEST_PROJECT:-}\" ] || printf 'name: %s\\nservices:\\n  web:\\n    name: other\\n' \"$MA_TEST_PROJECT\"\n" +
		"  [ -z \"${MA_TEST_IMAGE:-}\" ] || printf '    image: %s\\n' \"$MA_TEST_IMAGE\" ;;\n" +
		"'ps '*) for p in ${MA_TEST_RUNNING:-}; do echo \"$p\"; done ;;\n" +
		"*' exec -T postgres printenv POSTGRES_USER POSTGRES_DB') printf '%s\\n%s\\n' \"${MA_TEST_PG_USER-mailarchive}\" \"${MA_TEST_PG_DB-mailarchive}\" ;;\n" +
		"esac\nexit \"${MA_TEST_DOCKER_EXIT:-0}\"\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(shim), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Limit(t))
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // the repository's own script
	token := "ka-test-dummy"
	if os.Getenv("MA_TEST_NO_TOKEN") != "" {
		token = ""
	}
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "NODE_AUTH_TOKEN="+token)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	data, _ := os.ReadFile(log)
	argData, _ := os.ReadFile(log + ".args")
	return code, out.String(), errOut.String(), strings.Split(strings.TrimSpace(string(data)), "\n"),
		strings.Split(strings.TrimSpace(string(argData)), "\n")
}

// runMa runs the repository's ./archivum and returns the exit code, its output and
// the docker calls.
func runMa(t *testing.T, args ...string) (int, string, []string) {
	t.Helper()
	code, stdout, stderr, calls, _ := runScript(t, "archivum", args...)
	return code, stdout + stderr, calls
}

// TestMaWrapper (#585, part 6; #164): ./ka (1.7 to 1.10) and ./ma (until
// 1.6), the old names of ./archivum kept until 2.0, run ./archivum with
// every argument unchanged (spaces too) and with its exit code, and note the
// new name once on stderr, never on stdout; ./archivum prints no such note.
// Hints name ./archivum either way.
func TestMaWrapper(t *testing.T) {
	args := []string{"account", "add", "two words", "--host", "imap.example.com", ""}
	code, stdout, stderr, _, viaNew := runScript(t, "archivum", args...)
	if code != 0 || stderr != "" || stdout != "" {
		t.Errorf("./archivum: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for _, old := range []string{"ka", "ma"} {
		t.Run(old, func(t *testing.T) {
			note := "note: ./" + old + " is now ./archivum; ./" + old + " keeps working until 2.0\n"
			code, stdout, stderr, calls, viaOld := runScript(t, old, args...)
			if code != 0 || stderr != note || stdout != "" {
				t.Errorf("./%s: exit %d, stdout %q, stderr %q", old, code, stdout, stderr)
			}
			last := calls[len(calls)-1]
			if !strings.Contains(last, "-e ARCHIVUM_COMMAND=./archivum ") || !strings.HasSuffix(last, " archivum account add two words --host imap.example.com") {
				t.Errorf("./%s ran %q", old, last)
			}
			if !slices.Equal(viaOld, viaNew) || !slices.Contains(viaOld, "arg=two words") || viaOld[len(viaOld)-1] != "arg=" {
				t.Errorf("arguments through ./%s:\n%s\nthrough ./archivum:\n%s", old, strings.Join(viaOld, "\n"), strings.Join(viaNew, "\n"))
			}

			t.Setenv("MA_TEST_DOCKER_EXIT", "7")
			if code, _, stderr, _, _ := runScript(t, old, "sync"); code != 7 || stderr != note {
				t.Errorf("./%s with docker failing: exit %d, want 7; stderr %q", old, code, stderr)
			}

			// Without NODE_AUTH_TOKEN ./archivum first builds the image; when that
			// fails, it names the token and still ends with docker's code (#24).
			t.Setenv("MA_TEST_NO_TOKEN", "1")
			code, _, stderr, calls, _ = runScript(t, old, "sync")
			if code != 7 || !strings.HasPrefix(stderr, note) || !strings.Contains(stderr, "NODE_AUTH_TOKEN is not set") ||
				!strings.HasSuffix(calls[len(calls)-1], " build archivum") {
				t.Errorf("./%s with the build failing: exit %d, want 7; stderr %q; docker calls:\n%s", old, code, stderr, strings.Join(calls, "\n"))
			}
		})
	}
}

// TestKaOldImage (#164): an image of 1.10 or older (ghcr.io/keepia/archive
// up to 1.10, also as 1, latest or without a tag;
// ghcr.io/pklnx/mail-archive), pinned in .env or an override
// file, does not start with this docker-compose.yml (its binary reads no
// ARCHIVUM_* variable); ./archivum refuses before anything runs, naming the
// image and the fix. Other images go on.
func TestKaOldImage(t *testing.T) {
	for _, img := range []string{"ghcr.io/keepia/archive:1.10.0", "ghcr.io/keepia/archive:1.7", "ghcr.io/keepia/archive:1.10",
		"ghcr.io/keepia/archive:1", "ghcr.io/keepia/archive:latest", "ghcr.io/keepia/archive", "ghcr.io/pklnx/mail-archive:1.6.0"} {
		t.Setenv("MA_TEST_IMAGE", img)
		code, stdout, stderr, calls, _ := runScript(t, "archivum", "sync")
		if code != 1 || stdout != "" || !strings.Contains(stderr, "the image "+img+" is of release 1.10 or older") ||
			!strings.Contains(stderr, "ARCHIVUM_IMAGE, KEEPIA_ARCHIVE_IMAGE or MAIL_ARCHIVE_IMAGE") || !strings.Contains(stderr, `"Upgrading from keepia Archive"`) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", img, code, stdout, stderr)
		}
		for _, call := range calls {
			if call != "compose config" && !strings.HasPrefix(call, "ps ") {
				t.Errorf("%s: ./archivum ran docker %s", img, call)
			}
		}
	}
	for _, img := range []string{"ghcr.io/pklnx/archivum:1.11.0", "archivum:local", "ghcr.io/keepia/archive:1.11.0",
		"ghcr.io/keepia/archive:10", "ghcr.io/keepia/archive-other:1.10", "postgres:18"} {
		t.Setenv("MA_TEST_IMAGE", img)
		code, _, stderr, calls, _ := runScript(t, "archivum", "sync")
		if last := calls[len(calls)-1]; code != 0 || stderr != "" || !strings.HasSuffix(last, " archivum sync") {
			t.Errorf("%s: exit %d, stderr %q, last call %q", img, code, stderr, last)
		}
	}
}

// TestMaRestoreDumpRouting: ./archivum restore-dump --reconcile-only, which
// restore-dump prints and the docs give as the way back after a migrate or
// an interrupted restore, reaches the command; only a file goes through
// the restore (review round 2 of #518).
func TestMaRestoreDumpRouting(t *testing.T) {
	code, out, calls := runMa(t, "restore-dump", "--reconcile-only")
	last := calls[len(calls)-1]
	if code != 0 || !strings.Contains(last, " run --rm ") || !strings.HasSuffix(last, "archivum restore-dump --reconcile-only") {
		t.Errorf("--reconcile-only: exit %d\n%s\ndocker calls:\n%s", code, out, strings.Join(calls, "\n"))
	}

	code, out, calls = runMa(t, "restore-dump", filepath.Join(t.TempDir(), "missing.dump.enc"))
	if code != 2 || !strings.Contains(out, "no such file") || strings.Contains(strings.Join(calls, "\n"), "restore-dump") {
		t.Errorf("a missing file: exit %d\n%s\ndocker calls:\n%s", code, out, strings.Join(calls, "\n"))
	}

	if code, out, _ = runMa(t, "restore-dump"); code != 2 || !strings.Contains(out, "usage: ./archivum restore-dump [--plaintext] FILE") {
		t.Errorf("no argument: exit %d\n%s", code, out)
	}
}

// TestMaRestoreDumpFacts: ./archivum restore-dump decides nothing about a dump
// without encryption; it passes the facts to the holder, which refuses before
// "ready" (TestRestoreDumpHoldRefusesPlaintext): the dump's name, its header as
// read, --plaintext before or after FILE, and the keyring copy next to it, for
// a dump without encryption too. The shim's holder never says "ready", so no
// pg_restore follows.
func TestMaRestoreDumpFacts(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	plain := write("mailarchive-T.dump.enc", "PGDMP not encrypted")
	write("mailarchive-T.keyring", "the keyring copy")
	sealed := write("s.dump.enc", "MA-ENC1 encrypted")
	copyB64 := base64.StdEncoding.EncodeToString([]byte("the keyring copy"))

	for _, c := range []struct {
		name    string
		args    []string
		want    string // the holder's arguments
		keyring string // the keyring copy passed to it
	}{
		{"plain named .dump.enc with a keyring copy", []string{plain},
			"restore-dump --hold --dump-name=mailarchive-T.dump.enc --dump-header=plain", copyB64},
		{"sealed", []string{sealed}, "restore-dump --hold --dump-name=s.dump.enc --dump-header=sealed", ""},
		{"--plaintext before FILE", []string{"--plaintext", plain},
			"restore-dump --hold --dump-name=mailarchive-T.dump.enc --dump-header=plain --plaintext", copyB64},
		{"--plaintext after FILE", []string{plain, "--plaintext"},
			"restore-dump --hold --dump-name=mailarchive-T.dump.enc --dump-header=plain --plaintext", copyB64},
	} {
		code, out, calls := runMa(t, append([]string{"restore-dump"}, c.args...)...)
		all := strings.Join(calls, "\n")
		hold := -1
		for i, call := range calls {
			if strings.Contains(call, " restore-dump --hold ") {
				hold = i
			}
		}
		if code == 0 || hold < 0 || hold+1 >= len(calls) {
			t.Errorf("%s: exit %d\n%s\ndocker calls:\n%s", c.name, code, out, all)
			continue
		}
		if !strings.HasSuffix(calls[hold], c.want) {
			t.Errorf("%s: the holder got %q, want the suffix %q", c.name, calls[hold], c.want)
		}
		if strings.Contains(c.want, "--plaintext") != strings.Contains(calls[hold], "--plaintext") {
			t.Errorf("%s: --plaintext in %q", c.name, calls[hold])
		}
		if got := calls[hold+1]; got != "keyring-copy="+c.keyring {
			t.Errorf("%s: %s, want keyring-copy=%s", c.name, got, c.keyring)
		}
		if strings.Contains(all, "pg_restore") || strings.Contains(all, "unseal-stream") {
			t.Errorf("%s: a restore ran without \"ready\":\n%s", c.name, all)
		}
	}

	// Any other option goes to the plain command, as before.
	code, out, calls := runMa(t, "restore-dump", "--plaintext", "--reconcile-only")
	if last := calls[len(calls)-1]; code != 0 || !strings.HasSuffix(last, "archivum restore-dump --plaintext --reconcile-only") {
		t.Errorf("--plaintext --reconcile-only: exit %d\n%s\ndocker calls:\n%s", code, out, strings.Join(calls, "\n"))
	}
	if code, out, _ := runMa(t, "restore-dump", "--plaintext"); code != 2 || !strings.Contains(out, "usage: ./archivum restore-dump [--plaintext] FILE") {
		t.Errorf("--plaintext without FILE: exit %d\n%s", code, out)
	}
}

// TestMaPgToolsNoEnv: on the Docker path pg_dump and pg_restore run in the
// postgres container through `compose exec -T postgres`, which passes on no
// variable of the host, and never with -e or --env; the postgres service
// itself has only POSTGRES_* variables. This guard holds on the Docker path
// already.
func TestMaPgToolsNoEnv(t *testing.T) {
	const prefix = "compose --progress quiet exec -T postgres "
	check := func(what string, calls []string, tool string) {
		t.Helper()
		n := 0
		for _, call := range calls {
			if !strings.Contains(call, tool) {
				continue
			}
			n++
			if !strings.HasPrefix(call, prefix+tool+" ") {
				t.Errorf("%s: %q does not start with %q", what, call, prefix+tool)
			}
			for _, f := range strings.Fields(call) {
				if f == "-e" || f == "--env" || strings.HasPrefix(f, "--env=") || f == "--env-file" {
					t.Errorf("%s: %q passes variables", what, call)
				}
			}
		}
		if n == 0 {
			t.Errorf("%s: no %s call:\n%s", what, tool, strings.Join(calls, "\n"))
		}
	}

	code, out, calls := runMa(t, "backup", filepath.Join(t.TempDir(), "backups"))
	if code != 0 {
		t.Errorf("backup: exit %d\n%s", code, out)
	}
	check("backup", calls, "pg_dump")

	t.Setenv("MA_TEST_HOLDER_READY", "1")
	dir := t.TempDir()
	for _, c := range []struct{ name, data string }{{"plain.dump", "PGDMP plain"}, {"sealed.dump.enc", "MA-ENC1 sealed"}} {
		path := filepath.Join(dir, c.name)
		if err := os.WriteFile(path, []byte(c.data), 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, calls := runMa(t, "restore-dump", path)
		if code != 0 || !strings.Contains(out, "restored "+path) {
			t.Errorf("restore-dump %s: exit %d\n%s", c.name, code, out)
		}
		check("restore-dump "+c.name, calls, "pg_restore")
	}

	// Every pg_dump and pg_restore in the script, the encrypted backup's too.
	script, err := os.ReadFile("../../archivum")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`compose\s[^\n|;&]*\bpg_(dump|restore)\b`)
	found := re.FindAllString(string(script), -1)
	if len(found) < 3 {
		t.Errorf("found %d pg_dump/pg_restore calls in ./archivum: %q", len(found), found)
	}
	for _, m := range found {
		if m != "compose exec -T postgres pg_dump" && m != "compose exec -T postgres pg_restore" {
			t.Errorf("./archivum runs %q", m)
		}
	}

	compose, err := os.ReadFile("../../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Services map[string]struct {
			Environment map[string]any `yaml:"environment"`
			EnvFile     any            `yaml:"env_file"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(compose, &file); err != nil {
		t.Fatal(err)
	}
	pg, ok := file.Services["postgres"]
	if !ok || len(pg.Environment) == 0 {
		t.Fatalf("no postgres service environment in docker-compose.yml")
	}
	for name := range pg.Environment {
		if !strings.HasPrefix(name, "POSTGRES_") {
			t.Errorf("the postgres service gets %s", name)
		}
	}
	if pg.EnvFile != nil {
		t.Errorf("the postgres service has an env_file: %v", pg.EnvFile)
	}
}

// TestKaOtherProject (#585, part 7): before any Compose command, ./archivum
// refuses when containers of another Compose project run from its
// directory than the one `docker compose config` resolves (a changed
// COMPOSE_PROJECT_NAME under a running installation), naming both and the
// guide section; it then starts nothing. Containers of the same project,
// none, or a configuration Compose cannot resolve (whose error the next
// Compose command shows) let it go on. It asks for the containers of its
// own directory.
func TestKaOtherProject(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MA_TEST_PROJECT", "archivum")
	t.Setenv("MA_TEST_RUNNING", "keepia-archive archivum")
	code, stdout, stderr, calls, args := runScript(t, "archivum", "sync")
	if code != 1 || stdout != "" || !strings.Contains(stderr, "containers of the Compose project keepia-archive run from this directory") ||
		!strings.Contains(stderr, "would use the project archivum") || !strings.Contains(stderr, `"Rename the Compose project"`) {
		t.Errorf("another project: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for _, call := range calls {
		if call != "compose config" && !strings.HasPrefix(call, "ps ") {
			t.Errorf("another project: ./archivum ran docker %s", call)
		}
	}
	if !slices.Contains(args, "arg=label=com.docker.compose.project.working_dir="+repo) {
		t.Errorf("./archivum did not ask for the containers of %s:\n%s", repo, strings.Join(args, "\n"))
	}

	for _, c := range []struct{ name, project, running string }{
		{"the same project", "keepia-archive", "keepia-archive"},
		{"no container", "archivum", ""},
		{"no resolved project", "", "mail-archive"},
	} {
		t.Setenv("MA_TEST_PROJECT", c.project)
		t.Setenv("MA_TEST_RUNNING", c.running)
		code, stdout, stderr, calls, _ := runScript(t, "archivum", "sync")
		if last := calls[len(calls)-1]; code != 0 || stdout != "" || stderr != "" || !strings.HasSuffix(last, " archivum sync") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, last call %q", c.name, code, stdout, stderr, last)
		}
	}
}

// TestKaDatabaseNames (#585, part 7): ./archivum backup and restore-dump run
// pg_dump and pg_restore with the role and the database of the postgres
// container (ARCHIVUM_DB_NAME), and backup names the dump after the
// database: mailarchive-<time> in an installation from before 1.7,
// keepia_archive-<time> in one of 1.7 to 1.10, archivum-<time> in a new
// one. Without a database name it refuses
// before the backup note and before the restore.
func TestKaDatabaseNames(t *testing.T) {
	dump := filepath.Join(t.TempDir(), "mailarchive-T.dump")
	if err := os.WriteFile(dump, []byte("PGDMP plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MA_TEST_HOLDER_READY", "1")
	for _, db := range []string{"mailarchive", "keepia_archive", "archivum"} {
		t.Setenv("MA_TEST_PG_USER", db)
		t.Setenv("MA_TEST_PG_DB", db)
		code, out, calls := runMa(t, "backup", filepath.Join(t.TempDir(), "backups"))
		all := strings.Join(calls, "\n")
		note := regexp.MustCompile(` archivum backup --note-only ` + db + `-[0-9]{8}T[0-9]{6}Z\.dump$`)
		if code != 0 || !regexp.MustCompile(`(?m)`+note.String()).MatchString(all) ||
			!slices.Contains(calls, "compose --progress quiet exec -T postgres pg_dump --format=custom -U "+db+" -d "+db) ||
			!regexp.MustCompile(`wrote .*/`+db+`-[0-9]{8}T[0-9]{6}Z\.dump and`).MatchString(out) {
			t.Errorf("backup with %s: exit %d\n%s\ndocker calls:\n%s", db, code, out, all)
		}
		// A dump of the old name restores into the new database too.
		code, out, calls = runMa(t, "restore-dump", dump)
		if code != 0 || !slices.Contains(calls, "compose --progress quiet exec -T postgres pg_restore --no-owner --single-transaction --exit-on-error -U "+db+" -d "+db) {
			t.Errorf("restore-dump with %s: exit %d\n%s\ndocker calls:\n%s", db, code, out, strings.Join(calls, "\n"))
		}
	}

	for _, bad := range []string{"", "../x"} {
		t.Setenv("MA_TEST_PG_DB", bad)
		for _, args := range [][]string{{"backup", filepath.Join(t.TempDir(), "backups")}, {"restore-dump", dump}} {
			code, out, calls := runMa(t, args...)
			all := strings.Join(calls, "\n")
			if code != 1 || !strings.Contains(out, "could not read the database name") ||
				strings.Contains(all, "--note-only") || strings.Contains(all, "--hold") || strings.Contains(all, "pg_") {
				t.Errorf("%s with the database %q: exit %d\n%s\ndocker calls:\n%s", args[0], bad, code, out, all)
			}
		}
	}
}
