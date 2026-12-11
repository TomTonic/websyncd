package lock

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// isolate points the lock directory to a fresh temporary directory.
func isolate(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	old := dir
	dir = func() string { return d }
	t.Cleanup(func() { dir = old })
	return d
}

// TestAcquireIsExclusiveWhileHeld verifies that a second websyncd instance
// for the same resource and output file cannot start while the first one is
// running, no matter how long the first one has been running.
//
// This test covers Acquire and Release in the lock package.
//
// It acquires a lock, asserts that a second Acquire fails with ErrLocked,
// that a different resource/output pair is unaffected, and that the lock
// can be re-acquired after Release.
func TestAcquireIsExclusiveWhileHeld(t *testing.T) {
	isolate(t)
	l, err := Acquire("https://example.test/a", "/out/a")
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if _, err = Acquire("https://example.test/a", "/out/a"); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Acquire err = %v, want ErrLocked", err)
	}
	other, err := Acquire("https://example.test/b", "/out/a")
	if err != nil {
		t.Fatalf("Acquire for other resource: %v", err)
	}
	_ = other.Release()

	if err = l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	again, err := Acquire("https://example.test/a", "/out/a")
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	_ = again.Release()
}

// TestAcquireConcurrentHasSingleWinner verifies that instances racing for
// the same lock never both believe they hold it.
//
// This test covers the race between Acquire, Release and the lock file
// replacement in the lock package.
//
// N goroutines repeatedly acquire and release the same lock; a shared
// counter asserts that at most one holder exists at any time and that every
// round had exactly one winner among simultaneous attempts.
func TestAcquireConcurrentHasSingleWinner(t *testing.T) {
	isolate(t)
	const workers, rounds = 8, 50
	var holders, maxHolders atomic.Int32
	for round := 0; round < rounds; round++ {
		var wg sync.WaitGroup
		var winners atomic.Int32
		start := make(chan struct{})
		locks := make(chan *Lock, workers)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				l, err := Acquire("https://example.test/race", "/out/race")
				if err != nil {
					if !errors.Is(err, ErrLocked) {
						t.Errorf("Acquire: %v", err)
					}
					return
				}
				winners.Add(1)
				if n := holders.Add(1); n > maxHolders.Load() {
					maxHolders.Store(n)
				}
				locks <- l
			}()
		}
		close(start)
		wg.Wait()
		close(locks)
		if winners.Load() != 1 {
			t.Fatalf("round %d: %d winners, want exactly 1", round, winners.Load())
		}
		for l := range locks {
			holders.Add(-1)
			_ = l.Release()
		}
	}
	if maxHolders.Load() != 1 {
		t.Fatalf("max simultaneous holders = %d, want 1", maxHolders.Load())
	}
}

// TestAcquireAfterHolderIsKilled verifies that after a crash (SIGKILL, OOM
// kill) of a running instance, a restarted instance can take over at once
// instead of failing until some timeout expires.
//
// This test covers the crash safety of the lock package with a real second
// process.
//
// It starts a helper process that acquires the lock, checks that the lock is
// held, kills the helper with SIGKILL, and asserts that Acquire succeeds
// immediately although the lock file is still present.
func TestAcquireAfterHolderIsKilled(t *testing.T) {
	d := isolate(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldLock$") //nolint:gosec // G204: re-executes the test binary
	cmd.Env = append(os.Environ(), "WEBSYNCD_LOCK_HELPER=1", "WEBSYNCD_LOCK_DIR="+d)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	line, readErr := bufio.NewReader(stdout).ReadString('\n')
	if readErr != nil || line != "locked\n" {
		t.Fatalf("helper did not acquire lock: %q, %v", line, err)
	}

	if _, err = Acquire("https://example.test/crash", "/out/crash"); !errors.Is(err, ErrLocked) {
		t.Fatalf("Acquire while helper alive err = %v, want ErrLocked", err)
	}
	if err = cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = cmd.Wait()
	if _, err = os.Stat(lockPath("https://example.test/crash", "/out/crash")); err != nil {
		t.Fatalf("lock file should survive SIGKILL: %v", err)
	}

	l, err := Acquire("https://example.test/crash", "/out/crash")
	if err != nil {
		t.Fatalf("Acquire after SIGKILL: %v", err)
	}
	_ = l.Release()
}

// TestHelperHoldLock is not a real test: TestAcquireAfterHolderIsKilled runs
// it in a child process to hold the lock until the child is killed.
func TestHelperHoldLock(t *testing.T) {
	if os.Getenv("WEBSYNCD_LOCK_HELPER") != "1" {
		t.Skip("helper process only")
	}
	d := os.Getenv("WEBSYNCD_LOCK_DIR")
	dir = func() string { return d }
	if _, err := Acquire("https://example.test/crash", "/out/crash"); err != nil {
		t.Fatalf("helper Acquire: %v", err)
	}
	_, _ = os.Stdout.WriteString("locked\n")
	time.Sleep(time.Minute)
}

// TestReleaseIsIdempotent verifies that shutting down twice, or with a nil
// lock, never fails.
//
// This test covers Release in the lock package.
//
// It releases a nil lock and an acquired lock twice, and asserts that the
// lock file is removed after the first release.
func TestReleaseIsIdempotent(t *testing.T) {
	isolate(t)
	var nilLock *Lock
	if err := nilLock.Release(); err != nil {
		t.Fatalf("nil Release: %v", err)
	}
	l, err := Acquire("https://example.test/r", "/out/r")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("first Release: %v", err)
	}
	if _, err := os.Stat(l.path); !os.IsNotExist(err) {
		t.Fatalf("lock file still present after Release: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
}

// TestAcquireReportsUnusableDirectory verifies that a misconfigured temp
// directory produces a clear error instead of a misleading "already
// running" message.
//
// This test covers the error path of Acquire in the lock package.
//
// It points the lock directory to a missing path and asserts an error that
// is not ErrLocked.
func TestAcquireReportsUnusableDirectory(t *testing.T) {
	d := isolate(t)
	dir = func() string { return filepath.Join(d, "missing") }
	_, err := Acquire("https://example.test/x", "/out/x")
	if err == nil || errors.Is(err, ErrLocked) {
		t.Fatalf("Acquire err = %v, want I/O error", err)
	}
}

// TestAcquireRetriesWhenLockFileIsReplaced verifies that a competitor who
// opened the lock file just before the previous holder removed it does not
// end up holding a lock on a deleted file, which would let two instances run.
//
// This test covers the inode check and retry loop of Acquire in the lock
// package.
//
// A hook removes the lock file right after the first flock succeeds; the
// test asserts that Acquire retries, ends up holding the file that now
// exists at the lock path, and that a second Acquire is refused.
func TestAcquireRetriesWhenLockFileIsReplaced(t *testing.T) {
	isolate(t)
	calls := 0
	afterFlock = func(path string) {
		calls++
		if calls == 1 {
			_ = os.Remove(path)
		}
	}
	t.Cleanup(func() { afterFlock = func(string) {} })

	l, err := Acquire("https://example.test/swap", "/out/swap")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer func() { _ = l.Release() }()
	if calls != 2 {
		t.Fatalf("flock attempts = %d, want 2", calls)
	}
	held, _ := l.file.Stat()
	current, err := os.Stat(l.path)
	if err != nil || !os.SameFile(held, current) {
		t.Fatalf("lock does not guard the current lock file: %v", err)
	}
	if _, err := Acquire("https://example.test/swap", "/out/swap"); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Acquire err = %v, want ErrLocked", err)
	}
}

// TestAcquireGivesUpAfterRepeatedReplacement verifies that Acquire does not
// loop forever if the lock file keeps disappearing.
//
// This test covers the retry bound of Acquire in the lock package.
//
// A hook removes the lock file after every flock; the test asserts that
// Acquire stops with ErrLocked.
func TestAcquireGivesUpAfterRepeatedReplacement(t *testing.T) {
	isolate(t)
	afterFlock = func(path string) { _ = os.Remove(path) }
	t.Cleanup(func() { afterFlock = func(string) {} })
	if _, err := Acquire("https://example.test/flap", "/out/flap"); !errors.Is(err, ErrLocked) {
		t.Fatalf("Acquire err = %v, want ErrLocked", err)
	}
}
