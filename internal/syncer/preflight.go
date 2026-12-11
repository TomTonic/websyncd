package syncer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// PermissionsManualURL points to the README section that explains which
// file system permissions websyncd needs and how to grant them. Diagnostics
// of failed output checks link to it.
const PermissionsManualURL = "https://github.com/TomTonic/websyncd#file-permissions"

// accessProblem classifies why the output check failed; it selects the
// explanation and the suggested fixes in the diagnostic.
type accessProblem int

const (
	problemOther           accessProblem = iota // unexpected error, no specific advice
	problemDirCreate                            // a missing directory cannot be created or accessed
	problemDirWrite                             // no new files can be created in the output directory
	problemReadOnlyFS                           // the output directory is on a read-only mount
	problemReadFile                             // the existing output file cannot be read
	problemOwnerInherited                       // the owner of the existing file cannot be kept
	problemOwnerConfigured                      // the owner from OUTPUT_FILE_ATTRIBUTES cannot be set
	problemSticky                               // sticky directory forbids replacing another user's file
	problemNotRegular                           // OUTPUT_PATH names a directory
)

// errIsDirectory is the cause reported when OUTPUT_PATH is a directory.
var errIsDirectory = errors.New("is a directory, not a file")

// errStickyDirectory is the cause reported when a sticky directory forbids
// replacing the output file.
var errStickyDirectory = errors.New("directory has the sticky bit set and the file belongs to another user")

// chownFunc changes file ownership; a variable so tests can simulate the
// EPERM an unprivileged process gets, which they cannot provoke otherwise.
var chownFunc = os.Chown

// OutputAccessError reports that websyncd cannot write the output file in
// the way a sync would. Error returns a one-line summary; Report returns the
// full diagnostic with the running user, the relevant owners and modes, the
// suggested fixes and a link to PermissionsManualURL.
type OutputAccessError struct {
	// Problem describes what failed, e.g. "cannot create files in /data".
	Problem string
	// Err is the underlying error, usually an *os.PathError.
	Err error
	// Details holds the diagnostic lines that follow the summary.
	Details []string
}

// Error returns the one-line summary "output check failed: <problem>: <cause>".
func (e *OutputAccessError) Error() string {
	return fmt.Sprintf("output check failed: %s: %v", e.Problem, rootCause(e.Err))
}

// Unwrap returns the underlying error so callers can use errors.Is, for
// example with os.ErrPermission.
func (e *OutputAccessError) Unwrap() error { return e.Err }

// Report returns the summary line followed by the indented detail lines,
// ready to be logged one line at a time.
func (e *OutputAccessError) Report() []string {
	lines := []string{e.Error()}
	for _, d := range e.Details {
		lines = append(lines, "  "+d)
	}
	return lines
}

// CheckOutput verifies that a sync could write OutputPath, without any
// network access.
//
// It performs the file system steps of a sync on a probe file: it creates
// missing parent directories, creates a temporary file in the output
// directory, applies the mode and owner a replacement would get (from
// OUTPUT_FILE_ATTRIBUTES or inherited from the existing file), checks that
// an existing output file is a readable regular file and that a sticky
// directory does not forbid replacing it, and removes the probe file again.
// Because it tries the real operations, it also catches ACLs, read-only
// mounts and similar restrictions that mode bits do not show.
//
// Returns nil if a sync could write the file. Otherwise returns an
// *OutputAccessError whose Report explains the problem and how to fix it;
// the report is logged via Logf, but only when it differs from the previous
// failed check, so a retry loop does not repeat the same diagnostic.
//
// SyncWithReport calls CheckOutput before its first request, so a sync
// whose result could not be stored makes no HTTP request at all. app.Run
// calls it once at startup to refuse starting with an unusable OUTPUT_PATH.
func (s *Syncer) CheckOutput() error {
	err := s.checkOutput()
	if err == nil {
		s.lastCheckErr = ""
		return nil
	}
	if msg := err.Error(); msg != s.lastCheckErr {
		s.lastCheckErr = msg
		var accessErr *OutputAccessError
		if errors.As(err, &accessErr) {
			for _, line := range accessErr.Report() {
				s.logf("%s", line)
			}
		}
	}
	return err
}

// checkOutput runs the probe steps in the order a sync performs them.
func (s *Syncer) checkOutput() error {
	dir := filepath.Dir(s.OutputPath)
	if err := s.ensureOutputDir(dir); err != nil {
		p := problemDirCreate
		if s.OutputFileAttributesSet && errors.Is(err, os.ErrPermission) && isChownError(err) {
			p = problemOwnerConfigured
		}
		return s.accessError(classify(err, p), errPath(err, dir), err)
	}
	if err := s.checkExistingFile(dir); err != nil {
		return err
	}
	return s.probeWrite(dir)
}

// checkExistingFile verifies that an existing output file is a readable
// regular file that may be replaced.
func (s *Syncer) checkExistingFile(dir string) error {
	info, err := os.Stat(s.OutputPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return s.accessError(classify(err, problemDirCreate), dir, err)
	}
	if info.IsDir() {
		return s.accessError(problemNotRegular, s.OutputPath, errIsDirectory)
	}
	f, err := os.Open(s.OutputPath) //nolint:gosec // G304: path comes from validated config
	if err != nil {
		return s.accessError(classify(err, problemReadFile), s.OutputPath, err)
	}
	_ = f.Close()
	if dirInfo, statErr := os.Stat(dir); statErr == nil && stickyForbidsReplace(dirInfo, info, os.Geteuid()) {
		return s.accessError(problemSticky, s.OutputPath, errStickyDirectory)
	}
	return nil
}

// probeWrite creates a temporary file in dir, gives it the mode and owner a
// replacement would get, and removes it again.
func (s *Syncer) probeWrite(dir string) error {
	tmp, err := os.CreateTemp(dir, ".websyncd-check-*")
	if err != nil {
		return s.accessError(classify(err, problemDirWrite), dir, err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if closeErr := tmp.Close(); closeErr != nil {
		return s.accessError(classify(closeErr, problemDirWrite), dir, closeErr)
	}

	mode, uid, gid, applyOwnerGroup, err := s.resolveOutputFileAttributes()
	if err != nil {
		return s.accessError(problemOther, s.OutputPath, err)
	}
	if chmodErr := os.Chmod(tmpPath, mode); chmodErr != nil {
		return s.accessError(classify(chmodErr, problemOther), dir, chmodErr)
	}
	if !applyOwnerGroup {
		return nil
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		return s.accessError(problemOther, dir, err)
	}
	tmpUID, tmpGID, err := fileOwnerGroup(info)
	if err != nil {
		return s.accessError(problemOther, dir, err)
	}
	if tmpUID == uid && tmpGID == gid {
		return nil
	}
	if chownErr := chownFunc(tmpPath, uid, gid); chownErr != nil {
		p := problemOwnerInherited
		if s.OutputFileAttributesSet {
			p = problemOwnerConfigured
		}
		return s.accessError(classify(chownErr, p), s.OutputPath, chownErr)
	}
	return nil
}

// stickyForbidsReplace reports whether the sticky bit of the output
// directory forbids a process with effective uid euid to replace the
// existing file: only root, the file's owner and the directory's owner may
// rename over a file in a sticky directory.
func stickyForbidsReplace(dirInfo, fileInfo os.FileInfo, euid int) bool {
	if euid == 0 || dirInfo.Mode()&os.ModeSticky == 0 {
		return false
	}
	dirUID, _, dirErr := fileOwnerGroup(dirInfo)
	fileUID, _, fileErr := fileOwnerGroup(fileInfo)
	if dirErr != nil || fileErr != nil {
		return false
	}
	return fileUID != euid && dirUID != euid
}

// classify turns a read-only file system error into problemReadOnlyFS and
// keeps the given classification otherwise.
func classify(err error, p accessProblem) accessProblem {
	if errors.Is(err, syscall.EROFS) {
		return problemReadOnlyFS
	}
	return p
}

// errPath returns the path an *os.PathError names, or fallback.
func errPath(err error, fallback string) string {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Path
	}
	return fallback
}

// isChownError reports whether err came from a chown (os.Chown reports the
// operation as "chown" in its *os.PathError).
func isChownError(err error) bool {
	var pathErr *os.PathError
	return errors.As(err, &pathErr) && pathErr.Op == "chown"
}

// rootCause strips *os.PathError and similar wrappers so the summary shows
// "permission denied" instead of repeating the operation and path.
func rootCause(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return linkErr.Err
	}
	return err
}
