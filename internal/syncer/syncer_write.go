package syncer

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/TomTonic/websyncd/internal/format"
)

// writeResult describes the outcome of writing a downloaded response body to
// disk atomically, including metrics on transfer size, duration, and whether
// the local file was replaced.
type writeResult struct {
	TransferredBytes  int64
	TransferDuration  time.Duration
	NewFileSize       int64
	Replaced          bool
	ReplaceSkipReason string
}

// writeAtomically copies a response body to a temporary file, compares it with
// the existing target (if present), and atomically replaces the target if the
// content differs.
//
// The method enforces s.MaxDownloadBytes if configured, uses periodic
// progress logging via s.Logf, and emits detailed diagnostics for operational
// observability.
//
// Returns a writeResult describing the transfer metrics and replacement status,
// or an error if I/O operations fail.
func (s *Syncer) writeAtomically(body io.Reader) (writeResult, error) {
	result := writeResult{}
	dir := filepath.Dir(s.OutputPath)
	if err := s.ensureOutputDir(dir); err != nil {
		return result, err
	}

	// Cap the response body to detect runaway responses before disk exhaustion.
	// We request MaxDownloadBytes+1 so that reading exactly at the limit still
	// succeeds; the post-loop check below surfaces the error if exceeded.
	if s.MaxDownloadBytes > 0 {
		limit := s.MaxDownloadBytes + 1
		if limit <= 0 { // overflow guard for MaxDownloadBytes == math.MaxInt64
			limit = s.MaxDownloadBytes
		}
		body = io.LimitReader(body, limit)
	}

	tmp, err := os.CreateTemp(dir, ".websyncd-*")
	if err != nil {
		return result, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	copyStarted := time.Now()
	lastProgress := copyStarted
	lastProgressBytes := int64(0)
	progressInterval := s.ProgressLogInterval
	if progressInterval <= 0 {
		progressInterval = 5 * time.Second
	}

	buf := make([]byte, 32*1024)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			s.progress()
			written, writeErr := tmp.Write(buf[:n])
			result.TransferredBytes += int64(written)
			if writeErr != nil {
				result.TransferDuration = time.Since(copyStarted)
				return result, writeErr
			}
			if written != n {
				result.TransferDuration = time.Since(copyStarted)
				return result, io.ErrShortWrite
			}
		}

		now := time.Now()
		if now.Sub(lastProgress) >= progressInterval {
			intervalDuration := now.Sub(lastProgress)
			intervalBytes := result.TransferredBytes - lastProgressBytes
			intervalRate := float64(intervalBytes) / intervalDuration.Seconds()
			avgRate := float64(result.TransferredBytes) / now.Sub(copyStarted).Seconds()
			s.logf(
				"sync download progress: transferred=%s interval_rate=%s avg_rate=%s elapsed=%s",
				format.Bytes(result.TransferredBytes),
				format.Rate(intervalRate),
				format.Rate(avgRate),
				now.Sub(copyStarted).Truncate(time.Millisecond),
			)
			lastProgress = now
			lastProgressBytes = result.TransferredBytes
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			result.TransferDuration = time.Since(copyStarted)
			return result, readErr
		}
	}

	result.TransferDuration = time.Since(copyStarted)

	// Detect if the server sent more data than permitted.
	if s.MaxDownloadBytes > 0 && result.TransferredBytes > s.MaxDownloadBytes {
		return result, fmt.Errorf("response body exceeds maximum download size %s", format.Bytes(s.MaxDownloadBytes))
	}

	if syncErr := tmp.Sync(); syncErr != nil {
		return result, syncErr
	}
	if closeErr := tmp.Close(); closeErr != nil {
		return result, closeErr
	}

	newStat, err := os.Stat(tmpPath)
	if err != nil {
		return result, err
	}
	result.NewFileSize = newStat.Size()

	mode, uid, gid, applyOwnerGroup, err := s.resolveOutputFileAttributes()
	if err != nil {
		return result, err
	}
	if chmodErr := os.Chmod(tmpPath, mode); chmodErr != nil {
		return result, chmodErr
	}
	if applyOwnerGroup {
		tmpUID, tmpGID, idsErr := fileOwnerGroup(newStat)
		if idsErr != nil {
			return result, idsErr
		}
		if tmpUID != uid || tmpGID != gid {
			if chownErr := chownFunc(tmpPath, uid, gid); chownErr != nil {
				return result, chownErr
			}
		}
	}

	s.progress()
	if equal, eqErr := filesEqualIfPresent(tmpPath, s.OutputPath); eqErr != nil {
		return result, eqErr
	} else if equal {
		result.Replaced = false
		result.ReplaceSkipReason = "downloaded content is identical to local file"
		s.logf("sync file replace skipped: reason=%q size=%s", result.ReplaceSkipReason, format.Bytes(result.NewFileSize))
		cleanup = true
		return result, nil
	}

	s.progress()
	if err := os.Rename(tmpPath, s.OutputPath); err != nil {
		return result, err
	}
	result.Replaced = true
	s.logf("sync file replaced atomically: new_size=%s", format.Bytes(result.NewFileSize))
	cleanup = false
	return result, nil
}

// ensureOutputDir creates missing parent directories of the output file.
//
// Each directory the daemon creates gets a mode derived from the output file
// mode (see dirModeFor), set explicitly so the process umask does not
// interfere, and, when OUTPUT_FILE_ATTRIBUTES is set, its owner and group.
// Existing directories are never changed.
func (s *Syncer) ensureOutputDir(dir string) error {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return err
		}
		missing = append(missing, d)
		if parent := filepath.Dir(d); parent == d {
			break
		}
	}
	if len(missing) == 0 {
		return nil
	}

	fileMode, uid, gid, chown := s.OutputFileMode, s.OutputFileUID, s.OutputFileGID, s.OutputFileAttributesSet
	if !chown {
		fileMode = 0o644
	}
	mode := dirModeFor(fileMode)
	for i := len(missing) - 1; i >= 0; i-- {
		d := missing[i]
		if err := os.Mkdir(d, mode); err != nil && !os.IsExist(err) {
			return err
		}
		if err := os.Chmod(d, mode); err != nil {
			return err
		}
		if chown {
			if err := chownFunc(d, uid, gid); err != nil {
				return fmt.Errorf("set owner of created directory %s: %w", d, err)
			}
		}
		s.logf("sync created directory: path=%s mode=%#o", d, mode)
	}
	return nil
}

// dirModeFor derives the mode of a created parent directory from the output
// file mode: the owner always gets rwx (the daemon must create temporary
// files there), group and others get r-x wherever the file is readable for
// them, so everyone who may read the file can also reach it. 0644 becomes
// 0755, 0640 becomes 0750, 0600 becomes 0700.
func dirModeFor(fileMode os.FileMode) os.FileMode {
	m := os.FileMode(0o700)
	if fileMode&0o040 != 0 {
		m |= 0o050
	}
	if fileMode&0o004 != 0 {
		m |= 0o005
	}
	return m
}

func (s *Syncer) resolveOutputFileAttributes() (mode os.FileMode, uid int, gid int, applyOwnerGroup bool, err error) {
	if s.OutputFileAttributesSet {
		return s.OutputFileMode, s.OutputFileUID, s.OutputFileGID, true, nil
	}

	info, statErr := os.Stat(s.OutputPath)
	if statErr == nil {
		existingUID, existingGID, idsErr := fileOwnerGroup(info)
		if idsErr != nil {
			return 0, 0, 0, false, idsErr
		}
		return info.Mode().Perm(), existingUID, existingGID, true, nil
	}
	if !os.IsNotExist(statErr) {
		return 0, 0, 0, false, statErr
	}

	// Default for first-time write when no explicit attributes are configured:
	// owner/group from process defaults and world-readable permissions.
	return 0o644, 0, 0, false, nil
}

func fileOwnerGroup(info os.FileInfo) (uid int, gid int, err error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, 0, fmt.Errorf("unable to resolve file owner/group from file metadata")
	}
	return int(stat.Uid), int(stat.Gid), nil
}

// filesEqualIfPresent returns true if two files exist and have identical
// content. Returns false if the old file does not exist or differs.
func filesEqualIfPresent(newPath, oldPath string) (bool, error) {
	old, err := os.Open(oldPath) //nolint:gosec // G304: path comes from validated config and fixed output target
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = old.Close() }()

	newFile, err := os.Open(newPath) //nolint:gosec // G304: path is generated internally via CreateTemp
	if err != nil {
		return false, err
	}
	defer func() { _ = newFile.Close() }()

	newStat, err := newFile.Stat()
	if err != nil {
		return false, err
	}
	oldStat, err := old.Stat()
	if err != nil {
		return false, err
	}
	if newStat.Size() != oldStat.Size() {
		return false, nil
	}

	bufNew := make([]byte, 256*1024)
	bufOld := make([]byte, 256*1024)
	for {
		nNew, errNew := newFile.Read(bufNew)
		nOld, errOld := old.Read(bufOld)

		if nNew != nOld {
			return false, nil
		}
		if nNew > 0 && !bytes.Equal(bufNew[:nNew], bufOld[:nOld]) {
			return false, nil
		}

		if errNew == io.EOF && errOld == io.EOF {
			return true, nil
		}
		if errNew != nil && errNew != io.EOF {
			return false, errNew
		}
		if errOld != nil && errOld != io.EOF {
			return false, errOld
		}
		if errNew == io.EOF || errOld == io.EOF {
			return false, nil
		}
	}
}
