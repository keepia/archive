package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/config"
)

func TestPrepareDataDir(t *testing.T) {
	errBoom := errors.New("boom")
	tests := []struct {
		name     string
		missing  bool     // the directory does not exist yet
		files    []string // created in the directory
		isRoot   bool
		userns   bool
		writable []bool // answers of canWrite, in order
		checkErr error
		owner    uint32
		chownErr error

		wantChown  bool
		wantStdout string
		wantStderr []string
		notStderr  string
	}{
		{name: "writable", isRoot: true, writable: []bool{true}},
		{
			name: "missing, created by root", missing: true, isRoot: true, writable: []bool{false, true},
			wantChown: true, wantStdout: "owner set to UID 65532",
		},
		{
			name: "empty, owner 0", isRoot: true, writable: []bool{false, true},
			wantChown: true, wantStdout: "owner set to UID 65532",
		},
		{
			name: "only lost+found", files: []string{"lost+found"}, isRoot: true, writable: []bool{false, true},
			wantChown: true, wantStdout: "owner set to UID 65532",
		},
		{
			name: "not empty", files: []string{"messages"}, isRoot: true, writable: []bool{false},
			wantStderr: []string{"not empty", "sudo chown -R 65532:65532 data"}, notStderr: "podman",
		},
		{
			name: "not empty, user namespace", files: []string{"messages"}, isRoot: true, userns: true, writable: []bool{false},
			wantStderr: []string{"not empty", "alpine chown -R 65532:65532 /data", "podman unshare chown -R 65532:65532 data"},
			notStderr:  "sudo",
		},
		{
			name: "owner 1000", isRoot: true, owner: 1000, writable: []bool{false},
			wantStderr: []string{"belongs to UID 1000"},
		},
		{
			name: "not root", writable: []bool{false},
			wantStderr: []string{"does not run as root"},
		},
		{
			name: "check fails", isRoot: true, checkErr: errBoom,
			wantStderr: []string{"could not check", "boom"},
		},
		{
			name: "chown fails", isRoot: true, writable: []bool{false}, chownErr: errBoom,
			wantChown: true, wantStderr: []string{"could not be changed (boom)"},
		},
		{
			name: "still not writable", isRoot: true, writable: []bool{false, false},
			wantChown: true, wantStderr: []string{"even after changing its owner"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "data")
			if !tt.missing {
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range tt.files {
				if err := os.Mkdir(filepath.Join(dir, f), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			chowned := false
			calls := 0
			env := dataDirEnv{
				isRoot: tt.isRoot,
				userns: tt.userns,
				canWrite: func(string) (bool, error) {
					if tt.checkErr != nil {
						return false, tt.checkErr
					}
					calls++
					return tt.writable[calls-1], nil
				},
				owner: func(*os.File) (uint32, error) { return tt.owner, nil },
				chown: func(_ *os.File, uid, gid int) error {
					if uid != 65532 || gid != 65532 {
						t.Errorf("chown to %d:%d", uid, gid)
					}
					chowned = true
					return tt.chownErr
				},
			}
			var stdout, stderr bytes.Buffer
			prepareDataDir(dir, &stdout, &stderr, env)

			if _, err := os.Stat(dir); err != nil {
				t.Errorf("directory: %v", err)
			}
			if chowned != tt.wantChown {
				t.Errorf("chown called: %v, want %v", chowned, tt.wantChown)
			}
			if tt.wantStdout == "" && stdout.Len() > 0 || !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
			if len(tt.wantStderr) == 0 && stderr.Len() > 0 {
				t.Errorf("stderr = %q, want nothing", stderr.String())
			}
			for _, want := range tt.wantStderr {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr = %q, want %q", stderr.String(), want)
				}
			}
			if tt.notStderr != "" && strings.Contains(stderr.String(), tt.notStderr) {
				t.Errorf("stderr = %q, must not contain %q", stderr.String(), tt.notStderr)
			}
		})
	}
}

// chownedDir runs prepareDataDir as root on dir, which only its chown would
// make writable, and returns what it changed; inBetween runs after the
// owner was read.
func chownedDir(t *testing.T, dir string, inBetween func()) os.FileInfo {
	t.Helper()
	var changed os.FileInfo
	env := dataDirEnv{
		isRoot:   true,
		canWrite: func(string) (bool, error) { return changed != nil, nil },
		owner:    func(*os.File) (uint32, error) { inBetween(); return 0, nil },
		chown: func(f *os.File, _, _ int) (err error) {
			changed, err = f.Stat()
			return err
		},
	}
	var stdout, stderr bytes.Buffer
	prepareDataDir(dir, &stdout, &stderr, env)
	if changed == nil || stderr.Len() > 0 {
		t.Fatalf("no chown: %q", stderr.String())
	}
	return changed
}

func mkdirInfo(t *testing.T, dir string) os.FileInfo {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// TestPrepareDataSwap: the data directory is replaced by a symlink after
// its owner was read; the symlink's target is not changed. Counter-proof:
// open the path again before the chown.
func TestPrepareDataSwap(t *testing.T) {
	base := t.TempDir()
	dir, target := filepath.Join(base, "data"), filepath.Join(base, "target")
	want := mkdirInfo(t, dir)
	mkdirInfo(t, target)
	got := chownedDir(t, dir, func() {
		if err := errors.Join(os.Rename(dir, dir+".old"), os.Symlink(target, dir)); err != nil {
			t.Error(err)
		}
	})
	if !os.SameFile(got, want) {
		t.Error("the owner of another directory was changed")
	}
}

// TestPrepareDataSymlink: a data directory that is a symlink from the start
// still gets its target's owner set. Counter-proof: open it with
// O_NOFOLLOW.
func TestPrepareDataSymlink(t *testing.T) {
	base := t.TempDir()
	dir, target := filepath.Join(base, "data"), filepath.Join(base, "target")
	want := mkdirInfo(t, target)
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	if got := chownedDir(t, dir, func() {}); !os.SameFile(got, want) {
		t.Error("the owner of another directory was changed")
	}
}

func TestPrepareDataDirMkdirFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	prepareDataDir(filepath.Join(file, "data"), &stdout, &stderr, dataDirEnv{isRoot: true})
	if !strings.Contains(stderr.String(), "could not create the data directory") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestOpenBlobsNotWritable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write to any directory")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	t.Setenv(config.EnvCommand, "./archivum")
	_, err := openBlobs(dir)
	if err == nil || !strings.Contains(err.Error(), "is not writable for UID") ||
		!strings.Contains(err.Error(), "run ./archivum migrate") {
		t.Errorf("err = %v", err)
	}
}

// A parent directory that cannot be opened for the durability barrier is
// named; the data directory itself is writable.
func TestOpenBlobsUnreadableParent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read any directory")
	}
	parent := filepath.Join(t.TempDir(), "parent")
	dir := filepath.Join(parent, "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o300); err != nil { // traversable, not readable
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	_, err := openBlobs(dir)
	if err == nil || strings.Contains(err.Error(), "is not writable") ||
		!strings.Contains(err.Error(), "cannot synchronize its parent directory "+parent+", which must be readable") {
		t.Errorf("err = %v", err)
	}
}

func TestNotWritableError(t *testing.T) {
	cause := errors.New("mkdir /data/messages: permission denied")
	got := notWritableError("/data", 65532, "./archivum", cause).Error()
	want := "data directory /data is not writable for UID 65532 (the container user): " +
		"mkdir /data/messages: permission denied; run ./archivum migrate, or see " + linuxHostsURL
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// ./ma, the wrapper's old name set by a wrapper before 1.7, is the
	// wrapper too (#585, part 6).
	if got := notWritableError("/data", 65532, "./ma", cause).Error(); !strings.Contains(got, "; run ./ma migrate, or see ") {
		t.Errorf("./ma: got %s", got)
	}
	got = notWritableError("./data", 1000, "archivum", cause).Error()
	if strings.Contains(got, "container user") || strings.Contains(got, "./archivum") ||
		!strings.Contains(got, "UID 1000") || !strings.Contains(got, "make it writable for that user") {
		t.Errorf("got %s", got)
	}
	if !errors.Is(notWritableError("/data", 1, "x", cause), cause) {
		t.Error("cause not wrapped")
	}
}
