package syncer

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// unknownID is a uid and gid that no user or group database defines, so
// diagnostics render it as a bare number on every machine.
const unknownID = 2147480001

// TestDiagnoseExplainsProblemAndFixes verifies that the log tells the
// operator who websyncd runs as, who owns the output directory and file,
// why the access is needed, how to fix it in their setup, and where the
// manual is.
//
// This test covers the diagnostic of OutputAccessError in the syncer
// package, rendered for a fixed user so it does not depend on the machine.
//
// For every problem class it renders the diagnostic both for a container
// and for a plain binary and asserts the expected lines.
func TestDiagnoseExplainsProblemAndFixes(t *testing.T) {
	base := t.TempDir()
	out := filepath.Join(base, "out.txt")
	if err := os.WriteFile(out, []byte("x"), 0o644); err != nil { //nolint:gosec // G306: test file
		t.Fatal(err)
	}
	id := identity{uid: 65532, gid: 65532, groups: []int{65532}}

	cases := []struct {
		name      string
		problem   accessProblem
		container bool
		want      []string
	}{
		{"directory write in a container suggests host chown and root", problemDirWrite, true, []string{
			"running as: uid=65532 gid=65532 groups=65532",
			base + ": owner=",
			out + ": owner=",
			"needs write access to the directory",
			"fix one of:",
			"1. make " + base + " writable for uid 65532: on the Docker host: chown 65532:65532 <host path of " + base + ">",
			`2. run the container as root: user: "0:0" (compose) or --user 0:0 (docker run)`,
			"see " + PermissionsManualURL,
		}},
		{"directory write as binary suggests chown and another user", problemDirWrite, false, []string{
			"1. make " + base + " writable for uid 65532: chown 65532:65532 " + base,
			"2. run websyncd as a user that can write to " + base + " (for example with User= in a systemd unit)",
		}},
		{"inherited owner explains owner inheritance", problemOwnerInherited, true, []string{
			"gives the new file the owner and group of the file it replaces",
			"1. give " + out + " to uid 65532: on the Docker host: chown 65532:65532 <host path of " + out + "> (or delete the file)",
			`2. run the container as root`,
		}},
		{"unreadable file explains the comparison", problemReadFile, false, []string{
			"reads the existing file",
			"1. give " + out + " to uid 65532: chown 65532:65532 " + out + " (or delete the file)",
			"2. run websyncd as root",
		}},
		{"configured owner suggests root or own owner", problemOwnerConfigured, false, []string{
			"needs root",
			"1. run websyncd as root",
			"2. set OUTPUT_FILE_ATTRIBUTES to the process's own owner (65532:65532:<mode>) or remove it",
		}},
		{"sticky directory explains the sticky bit", problemSticky, false, []string{"sticky bit", "(or delete the file)"}},
		{"read-only mount in a container suggests removing :ro", problemReadOnlyFS, true, []string{
			"writable file system", "fix: mount the volume read-write (remove :ro from the volume definition)",
		}},
		{"read-only file system as binary suggests remount", problemReadOnlyFS, false, []string{"fix: remount the file system read-write"}},
		{"directory as output path suggests a file path", problemNotRegular, false, []string{"fix: set OUTPUT_PATH to a file path inside that directory"}},
		{"unexpected errors still name the user and the manual", problemOther, false, []string{"running as: uid=65532", "see " + PermissionsManualURL}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Syncer{OutputPath: out, InContainer: tc.container}
			path := base
			if tc.problem != problemDirWrite && tc.problem != problemDirCreate {
				path = out
			}
			text := strings.Join(s.diagnose(tc.problem, path, id), "\n")
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Fatalf("diagnostic lacks %q:\n%s", w, text)
				}
			}
			if tc.problem == problemOther && strings.Contains(text, "fix") {
				t.Fatalf("unexpected error should not suggest fixes:\n%s", text)
			}
		})
	}
}

// TestDiagnoseDirectoryCreateNamesExistingParent verifies that when a
// missing output directory cannot be created, the advice names the existing
// parent directory that needs write access, not the missing one.
//
// This test covers the fixes for problemDirCreate in the syncer package.
//
// It renders the diagnostic for a missing nested directory and asserts that
// the chown advice targets the closest existing ancestor.
func TestDiagnoseDirectoryCreateNamesExistingParent(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "a", "b")
	s := &Syncer{OutputPath: filepath.Join(missing, "out.txt")}
	text := strings.Join(s.diagnose(problemDirCreate, missing, identity{uid: unknownID, gid: unknownID}), "\n")
	if !strings.Contains(text, "make "+base+" writable for uid 2147480001: chown 2147480001:2147480001 "+base) {
		t.Fatalf("advice does not target the existing parent %s:\n%s", base, text)
	}
	if !strings.Contains(text, "running as: uid=2147480001 gid=2147480001 groups=2147480001") {
		t.Fatalf("identity without supplementary groups should list the primary group:\n%s", text)
	}
}

// TestOutputAccessErrorFormatting verifies the one-line summary and the
// indented report that websyncd logs for a failed output check.
//
// This test covers OutputAccessError in the syncer package.
//
// It asserts that the summary shows the cause without repeating the
// operation and path, that Unwrap exposes the cause, and that Report indents
// the detail lines below the summary.
func TestOutputAccessErrorFormatting(t *testing.T) {
	cause := &os.PathError{Op: "open", Path: "/data/.websyncd-check-1", Err: syscall.EACCES}
	e := &OutputAccessError{Problem: "cannot create files in /data", Err: cause, Details: []string{"running as: uid=1", "see x"}}
	if got, want := e.Error(), "cannot create files in /data: permission denied"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	if e.Unwrap() != cause {
		t.Fatalf("Unwrap() does not return the cause")
	}
	report := e.Report()
	if len(report) != 3 || report[0] != e.Error() || report[1] != "  running as: uid=1" {
		t.Fatalf("Report() = %q", report)
	}
	link := &os.LinkError{Op: "rename", Old: "a", New: "b", Err: syscall.EXDEV}
	if got := rootCause(link); got != syscall.EXDEV {
		t.Fatalf("rootCause(LinkError) = %v", got)
	}
}

// TestDescribeOwnerAndNames verifies that owners are shown with names where
// the system knows them and as plain numbers otherwise, so diagnostics stay
// readable inside containers without a user database entry.
//
// This test covers the owner and name helpers of the output diagnostic.
//
// It asserts the name of uid 0, a bare number for an unknown id, the owner
// line of a real directory and the line for a missing path.
func TestDescribeOwnerAndNames(t *testing.T) {
	if got := userName(0); !strings.HasPrefix(got, "0") {
		t.Fatalf("userName(0) = %q", got)
	}
	if got := userName(unknownID); got != "2147480001" {
		t.Fatalf("userName(unknown) = %q, want bare number", got)
	}
	if got := groupName(unknownID); got != "2147480001" {
		t.Fatalf("groupName(unknown) = %q, want bare number", got)
	}
	dir := t.TempDir()
	if got := describeOwner(dir); !strings.Contains(got, "owner=") || !strings.Contains(got, "mode=d") {
		t.Fatalf("describeOwner(dir) = %q", got)
	}
	if got := describeOwner(filepath.Join(dir, "missing")); !strings.Contains(got, "no such file") {
		t.Fatalf("describeOwner(missing) = %q", got)
	}
	if got := nearestExisting(filepath.Join(dir, "x", "y")); got != dir {
		t.Fatalf("nearestExisting() = %q, want %q", got, dir)
	}
}

// TestDiagnoseSuggestsChmodForOwnDirectory verifies that when websyncd owns
// the output directory but lacks write permission, the advice is to add the
// permission (chmod), not to change the owner it already has.
//
// This test covers the directory fix of the output diagnostic.
//
// It renders the advice for a directory owned by the test process, once as
// a plain binary and once in a container.
func TestDiagnoseSuggestsChmodForOwnDirectory(t *testing.T) {
	dir := t.TempDir()
	id := identity{uid: os.Geteuid(), gid: os.Getegid()}
	for _, tc := range []struct {
		container bool
		want      string
	}{
		{false, ": chmod u+rwx " + dir},
		{true, ": on the Docker host: chmod u+rwx <host path of " + dir + ">"},
	} {
		s := &Syncer{OutputPath: filepath.Join(dir, "out.txt"), InContainer: tc.container}
		text := strings.Join(s.diagnose(problemDirWrite, dir, id), "\n")
		if !strings.Contains(text, tc.want) {
			t.Fatalf("advice lacks %q:\n%s", tc.want, text)
		}
	}
}
