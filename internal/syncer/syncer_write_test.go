package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestWriteAtomically verifies atomic writes create the target file and handle directory permission errors.
//
// This test covers writeAtomically success path (create in nested directory and write contents)
// and failure when the target directory is not writable.
func TestWriteAtomically(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		tmp := t.TempDir()
		out := filepath.Join(tmp, "sub", "out.txt")
		s := &Syncer{OutputPath: out}
		result, err := s.writeAtomically(io.NopCloser(strings.NewReader("hello")))
		if err != nil {
			t.Fatalf("writeAtomically() error = %v", err)
		}
		if !result.Replaced {
			t.Fatalf("writeAtomically() did not replace output")
		}
		b, err := os.ReadFile(out) //nolint:gosec // G304: test reads from t.TempDir()-controlled path
		if err != nil {
			t.Fatalf("ReadFile() error = %v", err)
		}
		if string(b) != "hello" {
			t.Fatalf("file content = %q, want %q", string(b), "hello")
		}
	})

	t.Run("create fail", func(t *testing.T) {
		tmp := t.TempDir()
		dir := filepath.Join(tmp, "nowrite")
		if err := os.MkdirAll(dir, 0o500); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		out := filepath.Join(dir, "out.txt")
		s := &Syncer{OutputPath: out}
		defer func() { _ = os.Chmod(dir, 0o700) }() //nolint:gosec // G302: restoring temp-dir permissions after intentional restriction in test
		if _, err := s.writeAtomically(io.NopCloser(strings.NewReader("x"))); err == nil {
			t.Fatalf("writeAtomically() succeeded unexpectedly")
		}
	})
}

// TestSyncReplacesTargetAtomically verifies that an in-progress download never
// leaves a partially written file visible to readers.
//
// This test covers the writeAtomically helper used by Sync in the syncer package.
//
// It pre-creates the target file, triggers a sync, and then asserts the file
// contains the full new payload and no temporary files remain in the directory.
func TestSyncReplacesTargetAtomically(t *testing.T) {
	// User perspective: updated file should never be partially written.
	// System perspective: download writes temp file and renames over target.
	// Code perspective: existing target must become complete new payload.
	dir := t.TempDir()
	out := filepath.Join(dir, "state.txt")
	if err := os.WriteFile(out, []byte("old"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	head := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": []string{"v2"}}, Body: io.NopCloser(strings.NewReader(""))}
	get := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("new"))}
	fc := &fakeClient{queue: []response{{resp: head}, {resp: get}}}

	s := &Syncer{Client: fc, Resource: "https://example.invalid/resource", OutputPath: out}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	content, err := os.ReadFile(out) //nolint:gosec // G304: test uses a temp-dir path from t.TempDir
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(content) != "new" {
		t.Fatalf("content = %q, want %q", string(content), "new")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".websyncd-") {
			t.Fatalf("unexpected temp file left behind: %s", e.Name())
		}
	}
}

type cancelReadCloser struct {
	ctx context.Context
}

func (r *cancelReadCloser) Read(_ []byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *cancelReadCloser) Close() error { return nil }

type failingReadCloser struct {
	remaining int
	chunkSize int
	delay     time.Duration
	err       error
}

func (r *failingReadCloser) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, r.err
	}
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	n := r.chunkSize
	if n > r.remaining {
		n = r.remaining
	}
	if n > len(p) {
		n = len(p)
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	r.remaining -= n
	return n, nil
}

func (r *failingReadCloser) Close() error { return nil }

// TestSyncCancellationStopsDownloadAndCleansTempFile verifies that shutting down
// the service while a download is in progress does not leave stale temp files.
//
// This test covers context-cancellation handling in the Sync method of the
// syncer package.
//
// It uses a fake body whose Read blocks until the context is cancelled, then
// asserts that Sync returns context.Canceled and that no temporary file remains
// in the output directory.
func TestSyncCancellationStopsDownloadAndCleansTempFile(t *testing.T) {
	// User perspective: service shutdown should abort in-progress download safely.
	// System perspective: canceled context must stop stream and skip replacing target.
	// Code perspective: io.Copy should return context cancellation and cleanup temp file.
	dir := t.TempDir()
	out := filepath.Join(dir, "state.txt")
	ctx, cancel := context.WithCancel(context.Background())

	head := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}
	get := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: &cancelReadCloser{ctx: ctx}}
	fc := &fakeClient{queue: []response{{resp: head}, {resp: get}}}

	s := &Syncer{Client: fc, Resource: "https://example.invalid/resource", OutputPath: out}
	done := make(chan error, 1)
	go func() {
		done <- s.Sync(ctx)
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync() error = %v, want context canceled", err)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatalf("ReadDir() error = %v", readErr)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".websyncd-") {
			t.Fatalf("unexpected temp file left behind: %s", e.Name())
		}
	}
}

// TestSyncWithReportLogsProgressAndPartialTransferOnFailure verifies that users
// can trace long-running downloads via periodic rate logs and still see
// transferred bytes if the stream aborts.
//
// This test covers streaming observability in SyncWithReport within the syncer
// package.
//
// It simulates a GET body that transfers data in chunks and then fails,
// asserting progress logs are emitted and the partial transfer amount is kept
// in the report returned with the error.
func TestSyncWithReportLogsProgressAndPartialTransferOnFailure(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "state.txt")
	logLines := make([]string, 0, 8)

	client := &stubDoer{fn: func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodHead {
			resp := makeResp(http.StatusMethodNotAllowed, nil, "")
			resp.ProtoMajor = 2
			resp.ProtoMinor = 0
			return resp, nil
		}
		if req.Method == http.MethodGet {
			resp := makeResp(http.StatusOK, nil, "")
			resp.ProtoMajor = 2
			resp.ProtoMinor = 0
			resp.Body = &failingReadCloser{
				remaining: 4096,
				chunkSize: 1024,
				delay:     3 * time.Millisecond,
				err:       errors.New("upstream reset"),
			}
			return resp, nil
		}
		return nil, errors.New("unexpected")
	}}

	s := &Syncer{
		Client:              client,
		Resource:            "https://example.invalid/resource",
		OutputPath:          out,
		ProgressLogInterval: 1 * time.Millisecond,
		Logf: func(format string, args ...any) {
			logLines = append(logLines, fmt.Sprintf(format, args...))
		},
	}

	report, err := s.SyncWithReport(context.Background())
	if err == nil {
		t.Fatalf("SyncWithReport() error = nil, want transfer error")
	}
	if report.TransferBytes <= 0 {
		t.Fatalf("TransferBytes = %d, want > 0 on partial transfer", report.TransferBytes)
	}

	joined := strings.Join(logLines, "\n")
	if !strings.Contains(joined, "sync GET response: status=OK") {
		t.Fatalf("missing early GET response log, logs:\n%s", joined)
	}
	if !strings.Contains(joined, "sync download progress:") {
		t.Fatalf("missing periodic progress log, logs:\n%s", joined)
	}
	if !strings.Contains(joined, "sync download failed:") || !strings.Contains(joined, "transferred=") {
		t.Fatalf("missing failure log with transferred bytes, logs:\n%s", joined)
	}
}

// TestWriteAtomicallyEnforcesMaxDownloadBytes verifies that the daemon rejects a
// response body that exceeds the configured size limit, protecting against disk
// exhaustion caused by a runaway or compromised upstream server.
//
// This test covers the MaxDownloadBytes enforcement in writeAtomically within
// the syncer package.
//
// It sets MaxDownloadBytes to a small value, supplies a body that exceeds it,
// and asserts that writeAtomically returns an error. A body exactly at the limit
// must succeed.
func TestWriteAtomicallyEnforcesMaxDownloadBytes(t *testing.T) {
	t.Run("body exceeds limit returns error", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.txt")
		s := &Syncer{OutputPath: out, MaxDownloadBytes: 4}
		_, err := s.writeAtomically(strings.NewReader("hello!")) // 6 bytes > 4
		if err == nil {
			t.Fatalf("writeAtomically() succeeded, want error for oversized body")
		}
		if !strings.Contains(err.Error(), "maximum download size") {
			t.Fatalf("unexpected error message: %v", err)
		}
	})

	t.Run("body exactly at limit succeeds", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.txt")
		s := &Syncer{OutputPath: out, MaxDownloadBytes: 5}
		result, err := s.writeAtomically(strings.NewReader("hello")) // 5 bytes == 5
		if err != nil {
			t.Fatalf("writeAtomically() error = %v, want nil at exact limit", err)
		}
		if !result.Replaced {
			t.Fatalf("writeAtomically() did not replace output")
		}
	})

	t.Run("zero limit means unlimited", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.txt")
		s := &Syncer{OutputPath: out, MaxDownloadBytes: 0}
		result, err := s.writeAtomically(strings.NewReader("any content"))
		if err != nil {
			t.Fatalf("writeAtomically() error = %v, want nil when limit is 0", err)
		}
		if !result.Replaced {
			t.Fatalf("writeAtomically() did not replace output")
		}
	})
}

// TestWriteAtomicallyDefaultAttributesForNewFile verifies that when no
// explicit output attributes are configured and no target file exists yet,
// the created file is world-readable by default.
//
// This test covers the default attribute policy in writeAtomically.
//
// It writes a new file and asserts mode has ugo+r (at least 0444 bits).
func TestWriteAtomicallyDefaultAttributesForNewFile(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.txt")
	s := &Syncer{OutputPath: out}
	if _, err := s.writeAtomically(strings.NewReader("hello")); err != nil {
		t.Fatalf("writeAtomically() error = %v", err)
	}

	st, err := os.Stat(out)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if st.Mode().Perm()&0o444 != 0o444 {
		t.Fatalf("mode = %#o, want ugo+r bits set", st.Mode().Perm())
	}
}

// TestWriteAtomicallyInheritsExistingFileAttributes verifies that when no
// explicit output attributes are configured and a target file already exists,
// permissions and ownership are inherited by the replacement file.
//
// This test covers attribute inheritance in writeAtomically for replacements.
//
// It pre-creates a file with specific mode and asserts the replaced file keeps
// the same mode and owner/group ids.
func TestWriteAtomicallyInheritsExistingFileAttributes(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.txt")
	//nolint:gosec // Test intentionally verifies inherited group-readable mode.
	if err := os.WriteFile(out, []byte("old"), 0o640); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	beforeInfo, err := os.Stat(out)
	if err != nil {
		t.Fatalf("Stat(before) error = %v", err)
	}
	beforeUID, beforeGID, err := testFileOwnerGroup(beforeInfo)
	if err != nil {
		t.Fatalf("testFileOwnerGroup(before) error = %v", err)
	}

	s := &Syncer{OutputPath: out}
	if _, writeErr := s.writeAtomically(strings.NewReader("new")); writeErr != nil {
		t.Fatalf("writeAtomically() error = %v", writeErr)
	}

	afterInfo, err := os.Stat(out)
	if err != nil {
		t.Fatalf("Stat(after) error = %v", err)
	}
	afterUID, afterGID, err := testFileOwnerGroup(afterInfo)
	if err != nil {
		t.Fatalf("testFileOwnerGroup(after) error = %v", err)
	}

	if afterInfo.Mode().Perm() != beforeInfo.Mode().Perm() {
		t.Fatalf("mode changed: got %#o want %#o", afterInfo.Mode().Perm(), beforeInfo.Mode().Perm())
	}
	if afterUID != beforeUID || afterGID != beforeGID {
		t.Fatalf("owner/group changed: got %d:%d want %d:%d", afterUID, afterGID, beforeUID, beforeGID)
	}
}

func testFileOwnerGroup(info os.FileInfo) (uid int, gid int, err error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, 0, fmt.Errorf("missing syscall stat metadata")
	}
	return int(stat.Uid), int(stat.Gid), nil
}

// TestWriteAtomicallyCreatesReadableParentDirectories verifies that when
// websyncd creates the directories leading to the output file, everyone who
// is allowed to read the file can also traverse those directories, and that
// configured ownership applies to them as well.
//
// This test covers parent directory creation in the syncer package.
//
// For a nested, not yet existing output path it checks the mode of every
// created directory (independent of a restrictive umask), the ownership
// when OUTPUT_FILE_ATTRIBUTES is set, and that an existing directory is not
// modified.
func TestWriteAtomicallyCreatesReadableParentDirectories(t *testing.T) {
	oldUmask := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(oldUmask) })
	uid, gid := os.Getuid(), os.Getgid()

	cases := []struct {
		name     string
		attrsSet bool
		fileMode os.FileMode
		wantDir  os.FileMode
	}{
		{"default attributes give world-traversable dirs", false, 0, 0o755},
		{"group-readable file gives group-traversable dirs", true, 0o640, 0o750},
		{"private file gives private dirs", true, 0o600, 0o700},
		{"world-readable file", true, 0o644, 0o755},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, 0o711); err != nil { //nolint:gosec // G302: directory must stay traversable for the test
				t.Fatalf("chmod root: %v", err)
			}
			out := filepath.Join(root, "a", "b", "c", "file.txt")
			s := &Syncer{
				OutputPath:              out,
				OutputFileAttributesSet: tc.attrsSet,
				OutputFileMode:          tc.fileMode,
				OutputFileUID:           uid,
				OutputFileGID:           gid,
			}
			if _, err := s.writeAtomically(strings.NewReader("data")); err != nil {
				t.Fatalf("writeAtomically: %v", err)
			}
			for _, d := range []string{"a", "a/b", "a/b/c"} {
				info, err := os.Stat(filepath.Join(root, d))
				if err != nil {
					t.Fatalf("stat %s: %v", d, err)
				}
				if got := info.Mode().Perm(); got != tc.wantDir {
					t.Fatalf("mode of %s = %#o, want %#o", d, got, tc.wantDir)
				}
				gotUID, gotGID, err := testFileOwnerGroup(info)
				if err != nil || gotUID != uid || gotGID != gid {
					t.Fatalf("owner of %s = %d:%d (%v), want %d:%d", d, gotUID, gotGID, err, uid, gid)
				}
			}
			if info, _ := os.Stat(root); info.Mode().Perm() != 0o711 {
				t.Fatalf("existing directory was modified: %#o", info.Mode().Perm())
			}
		})
	}
}

// TestDirModeFor verifies the rule that maps the output file mode to the
// mode of created parent directories.
//
// This test covers dirModeFor in the syncer package.
//
// It checks that read permission becomes read+execute and that the owner
// always keeps full access.
func TestDirModeFor(t *testing.T) {
	cases := []struct{ in, want os.FileMode }{
		{0o644, 0o755}, {0o640, 0o750}, {0o600, 0o700}, {0o444, 0o755}, {0o604, 0o705}, {0o000, 0o700},
	}
	for _, tc := range cases {
		if got := dirModeFor(tc.in); got != tc.want {
			t.Fatalf("dirModeFor(%#o) = %#o, want %#o", tc.in, got, tc.want)
		}
	}
}
