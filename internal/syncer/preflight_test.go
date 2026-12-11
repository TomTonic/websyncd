package syncer

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// skipIfRoot skips tests that rely on permission bits, which root ignores.
func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not restrict root")
	}
}

// failChown makes chownFunc fail with EPERM for the duration of the test,
// like it does for an unprivileged process giving a file to another user.
func failChown(t *testing.T) {
	t.Helper()
	orig := chownFunc
	chownFunc = func(name string, _, _ int) error {
		return &os.PathError{Op: "chown", Path: name, Err: syscall.EPERM}
	}
	t.Cleanup(func() { chownFunc = orig })
}

// otherGroup returns a group of the process that differs from the group a
// new file in dir gets, so a file can be given to it without root.
func otherGroup(t *testing.T, dir string) int {
	t.Helper()
	probe := filepath.Join(dir, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(probe)
	_, newGID, _ := fileOwnerGroup(info)
	groups, _ := os.Getgroups()
	for _, g := range groups {
		if g != newGID {
			return g
		}
	}
	t.Skip("process has no second group")
	return 0
}

// TestCheckOutput verifies that websyncd tells the operator, before any
// download, whether the output file can be written, and names the exact
// problem when it cannot.
//
// This test covers CheckOutput in the syncer package, which app.Run calls at
// startup and SyncWithReport before every request.
//
// Each case prepares a file system situation and asserts either success
// (with missing directories created and no probe file left behind) or an
// *OutputAccessError whose summary names the problem.
func TestCheckOutput(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, base string) *Syncer
		want  string // substring of the error; empty means success
	}{
		{"accepts a new file in missing nested directories", func(_ *testing.T, base string) *Syncer {
			return &Syncer{OutputPath: filepath.Join(base, "a", "b", "out.txt")}
		}, ""},
		{"accepts an existing readable file", func(t *testing.T, base string) *Syncer {
			out := filepath.Join(base, "out.txt")
			if err := os.WriteFile(out, []byte("x"), 0o644); err != nil { //nolint:gosec // G306: test file
				t.Fatal(err)
			}
			return &Syncer{OutputPath: out}
		}, ""},
		{"rejects a directory without write permission", func(t *testing.T, base string) *Syncer {
			skipIfRoot(t)
			dir := filepath.Join(base, "ro")
			mustReadOnlyDir(t, dir)
			return &Syncer{OutputPath: filepath.Join(dir, "out.txt")}
		}, "cannot create files in"},
		{"rejects a missing directory below a read-only parent", func(t *testing.T, base string) *Syncer {
			skipIfRoot(t)
			dir := filepath.Join(base, "ro")
			mustReadOnlyDir(t, dir)
			return &Syncer{OutputPath: filepath.Join(dir, "sub", "out.txt")}
		}, "cannot create or access directory"},
		{"rejects an unreadable existing file", func(t *testing.T, base string) *Syncer {
			skipIfRoot(t)
			out := filepath.Join(base, "out.txt")
			if err := os.WriteFile(out, []byte("x"), 0o200); err != nil {
				t.Fatal(err)
			}
			return &Syncer{OutputPath: out}
		}, "cannot read existing file"},
		{"rejects an output path that is a directory", func(_ *testing.T, base string) *Syncer {
			return &Syncer{OutputPath: base}
		}, "is a directory"},
		{"rejects an owner from OUTPUT_FILE_ATTRIBUTES it cannot set", func(t *testing.T, base string) *Syncer {
			failChown(t)
			return &Syncer{OutputPath: filepath.Join(base, "out.txt"), OutputFileAttributesSet: true, OutputFileMode: 0o644, OutputFileUID: os.Geteuid() + 1, OutputFileGID: os.Getegid()}
		}, "cannot set owner"},
		{"rejects keeping an owner of the existing file it cannot set", func(t *testing.T, base string) *Syncer {
			out := filepath.Join(base, "out.txt")
			if err := os.WriteFile(out, []byte("x"), 0o644); err != nil { //nolint:gosec // G306: test file
				t.Fatal(err)
			}
			if err := os.Chown(out, -1, otherGroup(t, base)); err != nil {
				t.Fatal(err)
			}
			failChown(t)
			return &Syncer{OutputPath: out}
		}, "cannot keep the owner of existing file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			s := tc.setup(t, base)
			err := s.CheckOutput()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("CheckOutput() error = %v, want nil", err)
				}
				assertNoProbeFiles(t, filepath.Dir(s.OutputPath))
				return
			}
			var accessErr *OutputAccessError
			if !errors.As(err, &accessErr) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckOutput() error = %v, want *OutputAccessError containing %q", err, tc.want)
			}
			if !strings.HasPrefix(err.Error(), "output check failed: ") {
				t.Fatalf("summary %q lacks the common prefix", err.Error())
			}
		})
	}
}

// TestCheckOutputLogsDiagnosticOnce verifies that the permission diagnostic
// appears in the log once per distinct problem, so retries after a failed
// sync do not flood the log with the same advice.
//
// This test covers the logging of CheckOutput in the syncer package.
//
// It fails the check twice (one diagnostic), repairs the directory (no
// output), and breaks it again (a new diagnostic).
func TestCheckOutputLogsDiagnosticOnce(t *testing.T) {
	skipIfRoot(t)
	dir := filepath.Join(t.TempDir(), "out")
	mustReadOnlyDir(t, dir)
	var reports int
	s := &Syncer{OutputPath: filepath.Join(dir, "out.txt"), Logf: func(format string, args ...any) {
		if strings.HasPrefix(format, "%s") && len(args) == 1 && strings.HasPrefix(args[0].(string), "output check failed") {
			reports++
		}
	}}

	steps := []struct {
		mode    os.FileMode
		wantErr bool
		reports int
	}{
		{0o555, true, 1},
		{0o555, true, 1},
		{0o755, false, 1},
		{0o555, true, 2},
	}
	for i, step := range steps {
		if err := os.Chmod(dir, step.mode); err != nil { //nolint:gosec // G302: test directory mode
			t.Fatal(err)
		}
		err := s.CheckOutput()
		if (err != nil) != step.wantErr || reports != step.reports {
			t.Fatalf("step %d: err = %v, reports = %d; want error %t, reports %d", i, err, reports, step.wantErr, step.reports)
		}
	}
}

// TestSyncMakesNoRequestWhenOutputUnwritable verifies that a sync whose
// result could not be stored does not contact the server at all.
//
// This test covers the output check at the start of SyncWithReport.
//
// It points the output into a read-only directory, runs a sync against a
// counting test server and asserts an *OutputAccessError and zero requests.
func TestSyncMakesNoRequestWhenOutputUnwritable(t *testing.T) {
	skipIfRoot(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "ro")
	mustReadOnlyDir(t, dir)

	s := &Syncer{Client: &http.Client{Timeout: 5 * time.Second}, Resource: server.URL, OutputPath: filepath.Join(dir, "out.txt")}
	_, err := s.SyncWithReport(t.Context())
	var accessErr *OutputAccessError
	if !errors.As(err, &accessErr) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("SyncWithReport() error = %v, want *OutputAccessError wrapping a permission error", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("server received %d requests, want 0", n)
	}
}

// TestStickyForbidsReplace verifies that websyncd recognizes directories
// like /tmp, where the sticky bit stops it from replacing a file that
// belongs to another user, before it downloads anything.
//
// This test covers the sticky-bit rule of the output check; real foreign
// files need root, so it uses synthetic file information.
//
// It asserts the rule for root, the file owner, the directory owner, a
// stranger, and a directory without the sticky bit.
func TestStickyForbidsReplace(t *testing.T) {
	sticky := fakeInfo{mode: os.ModeDir | os.ModeSticky | 0o777, uid: 10}
	plain := fakeInfo{mode: os.ModeDir | 0o777, uid: 10}
	file := fakeInfo{mode: 0o644, uid: 20}
	cases := []struct {
		name string
		dir  fakeInfo
		euid int
		want bool
	}{
		{"forbids a stranger in a sticky directory", sticky, 30, true},
		{"allows the file owner", sticky, 20, false},
		{"allows the directory owner", sticky, 10, false},
		{"allows root", sticky, 0, false},
		{"allows anyone without the sticky bit", plain, 30, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stickyForbidsReplace(tc.dir, file, tc.euid); got != tc.want {
				t.Fatalf("stickyForbidsReplace() = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestClassifyReadOnlyFileSystem verifies that a read-only mount is reported
// as such, so the operator is told to remount instead of to chown.
//
// This test covers the error classification of the output check.
//
// It asserts that EROFS overrides the given classification and that other
// errors keep it.
func TestClassifyReadOnlyFileSystem(t *testing.T) {
	rofs := &os.PathError{Op: "open", Path: "/data/x", Err: syscall.EROFS}
	if got := classify(rofs, problemDirWrite); got != problemReadOnlyFS {
		t.Fatalf("classify(EROFS) = %v, want problemReadOnlyFS", got)
	}
	if got := classify(os.ErrPermission, problemDirWrite); got != problemDirWrite {
		t.Fatalf("classify(EACCES) = %v, want problemDirWrite", got)
	}
}

// mustReadOnlyDir creates dir with mode 0555, so nobody but root can
// create files in it.
func mustReadOnlyDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil { //nolint:gosec // G302: test directory mode
		t.Fatal(err)
	}
	// Restore write access so t.TempDir cleanup can remove the directory.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) }) //nolint:gosec // G302: test directory mode
}

func assertNoProbeFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".websyncd-check-") {
			t.Fatalf("probe file %s was left behind", e.Name())
		}
	}
}

// fakeInfo is a synthetic os.FileInfo with an owner, for rules that would
// otherwise need files owned by other users.
type fakeInfo struct {
	mode os.FileMode
	uid  uint32
}

func (f fakeInfo) Name() string       { return "fake" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() os.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }
