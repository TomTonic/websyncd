// Package lock provides an exclusive, crash-safe instance lock that prevents
// two websyncd processes from syncing the same resource into the same file.
package lock

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrLocked is returned by Acquire when another live process (or another
// open Lock in this process) already holds the lock for the same
// resource/output combination.
var ErrLocked = errors.New("lock already held")

// maxAcquireAttempts bounds the retries when the lock file is replaced
// between open and flock by a concurrent Release.
const maxAcquireAttempts = 5

// dir is the directory for lock files; a variable so tests can isolate it.
var dir = os.TempDir

// afterFlock runs between flock and the inode check; tests use it to replace
// the lock file at exactly that moment.
var afterFlock = func(string) {}

// Lock is an acquired instance lock. It must be released via Release when
// the work it guards is complete; if the process dies first, the operating
// system releases it automatically.
type Lock struct {
	path string
	file *os.File
}

// Acquire takes the exclusive lock for the given url+outputPath pair.
//
// url and outputPath are hashed together (SHA-256) into a lock-file name in
// os.TempDir(), so instances for different combinations do not interfere.
//
// The lock is an advisory flock(2) on that file, held for as long as the
// returned Lock (and thus its file descriptor) is open. The kernel drops it
// when the process exits for any reason, including SIGKILL or an OOM kill,
// so a restarted instance can acquire it immediately; there is no expiry
// while the holder is alive. The file contains the holder's PID for
// diagnosis only.
//
// Returns a *Lock on success, ErrLocked if another holder exists, or an
// error if the lock file cannot be opened or locked.
//
// Typical call site is app.Run, which holds the lock for the daemon's
// lifetime and calls Release on shutdown.
func Acquire(url, outputPath string) (*Lock, error) {
	path := lockPath(url, outputPath)
	for attempt := 0; attempt < maxAcquireAttempts; attempt++ {
		l, retry, err := tryAcquire(path)
		if !retry {
			return l, err
		}
	}
	return nil, ErrLocked
}

// tryAcquire opens and flocks path once. retry is true when the file was
// unlinked or replaced by a concurrent Release after it was opened: the lock
// then guards a stale inode and must be taken on the new file instead.
func tryAcquire(path string) (l *Lock, retry bool, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: path is derived from a SHA-256 hash, not raw user input
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // G115: file descriptors fit into int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, ErrLocked
		}
		return nil, false, fmt.Errorf("lock %s: %w", path, err)
	}
	afterFlock(path)
	opened, err1 := f.Stat()
	current, err2 := os.Stat(path)
	if err1 != nil || err2 != nil || !os.SameFile(opened, current) {
		_ = f.Close()
		return nil, true, nil
	}
	if err := f.Truncate(0); err == nil {
		_, _ = fmt.Fprintf(f, "pid=%d\n", os.Getpid())
	}
	return &Lock{path: path, file: f}, false, nil
}

// Release removes the lock file and releases the lock, allowing another
// process to acquire it.
//
// The file is unlinked before the descriptor is closed, so a competitor that
// opened the old file meanwhile notices the replacement and retries.
// Release is idempotent and safe on a nil receiver; it is meant for defer.
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	rmErr := os.Remove(l.path)
	if os.IsNotExist(rmErr) {
		rmErr = nil
	}
	closeErr := l.file.Close()
	l.file = nil
	return errors.Join(rmErr, closeErr)
}

func lockPath(url, outputPath string) string {
	sum := sha256.Sum256([]byte(url + "|" + outputPath))
	name := "websyncd-" + hex.EncodeToString(sum[:]) + ".lock"
	return filepath.Join(dir(), name)
}
