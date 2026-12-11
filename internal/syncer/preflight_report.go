package syncer

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// identity describes the effective user and groups of the process; it is a
// struct so tests can render diagnostics for a fixed user.
type identity struct {
	uid, gid int
	groups   []int
}

// currentIdentity returns the effective uid, gid and supplementary groups.
func currentIdentity() identity {
	groups, _ := os.Getgroups()
	return identity{uid: os.Geteuid(), gid: os.Getegid(), groups: groups}
}

// accessError builds the *OutputAccessError for problem p at path.
func (s *Syncer) accessError(p accessProblem, path string, err error) error {
	return &OutputAccessError{
		Problem: describeProblem(p, path, s),
		Err:     err,
		Details: s.diagnose(p, path, currentIdentity()),
	}
}

// describeProblem returns the short problem text of the summary line.
func describeProblem(p accessProblem, path string, s *Syncer) string {
	switch p {
	case problemDirCreate:
		return "cannot create or access directory " + path
	case problemDirWrite:
		return "cannot create files in " + path
	case problemReadOnlyFS:
		return path + " is on a read-only file system"
	case problemReadFile:
		return "cannot read existing file " + path
	case problemOwnerInherited:
		return "cannot keep the owner of existing file " + path
	case problemOwnerConfigured:
		return fmt.Sprintf("cannot set owner %d:%d from OUTPUT_FILE_ATTRIBUTES", s.OutputFileUID, s.OutputFileGID)
	case problemSticky:
		return "cannot replace " + path
	case problemNotRegular:
		return "OUTPUT_PATH " + path
	default:
		return "cannot prepare " + path
	}
}

// diagnose returns the detail lines: who websyncd runs as, owner and mode
// of the output directory and file, why the access is needed, how to fix
// it, and where to read more.
func (s *Syncer) diagnose(p accessProblem, path string, id identity) []string {
	lines := []string{"running as: " + describeIdentity(id)}
	dir := filepath.Dir(s.OutputPath)
	if existing := nearestExisting(dir); existing != "" {
		lines = append(lines, describeOwner(existing))
	}
	if info, err := os.Stat(s.OutputPath); err == nil && !info.IsDir() {
		lines = append(lines, describeOwner(s.OutputPath))
	}
	if why := explain(p); why != "" {
		lines = append(lines, why)
	}
	fixes := s.fixes(p, path, id)
	switch len(fixes) {
	case 0:
	case 1:
		lines = append(lines, "fix: "+fixes[0])
	default:
		lines = append(lines, "fix one of:")
		for i, f := range fixes {
			lines = append(lines, fmt.Sprintf("  %d. %s", i+1, f))
		}
	}
	return append(lines, "see "+PermissionsManualURL)
}

// explain says why websyncd needs the access that failed.
func explain(p accessProblem) string {
	switch p {
	case problemDirCreate, problemDirWrite:
		return "websyncd writes a temporary file into the output directory and renames it over the output file, so it needs write access to the directory."
	case problemReadOnlyFS:
		return "the output directory must be on a writable file system."
	case problemReadFile:
		return "websyncd reads the existing file to avoid replacing it with identical content."
	case problemOwnerInherited:
		return "without OUTPUT_FILE_ATTRIBUTES, websyncd gives the new file the owner and group of the file it replaces; giving a file to another user needs root."
	case problemOwnerConfigured:
		return "giving a file to another user needs root."
	case problemSticky:
		return "in a directory with the sticky bit only root, the file's owner and the directory's owner may replace a file."
	default:
		return ""
	}
}

// fixes returns the suggested remedies for problem p, adapted to whether
// websyncd runs in a container (host paths, container user) or not.
func (s *Syncer) fixes(p accessProblem, path string, id identity) []string {
	owner := fmt.Sprintf("%d:%d", id.uid, id.gid)
	runAsRoot := "run websyncd as root"
	if s.InContainer {
		runAsRoot = `run the container as root: user: "0:0" (compose) or --user 0:0 (docker run)`
	}
	switch p {
	case problemDirCreate, problemDirWrite:
		// A directory that cannot be created needs write access to its
		// closest existing ancestor.
		if existing := nearestExisting(path); p == problemDirCreate && existing != "" {
			path = existing
		}
		return []string{
			fmt.Sprintf("make %s writable for uid %d: %s", path, id.uid, s.grantWriteCommand(owner, path, id.uid)),
			s.runAs("a user that can write to " + path),
		}
	case problemReadOnlyFS:
		if s.InContainer {
			return []string{"mount the volume read-write (remove :ro from the volume definition)"}
		}
		return []string{"remount the file system read-write or choose an OUTPUT_PATH on a writable file system"}
	case problemReadFile, problemOwnerInherited, problemSticky:
		return []string{
			fmt.Sprintf("give %s to uid %d: %s (or delete the file)", path, id.uid, s.chownCommand(owner, path)),
			runAsRoot,
		}
	case problemOwnerConfigured:
		return []string{
			runAsRoot,
			fmt.Sprintf("set OUTPUT_FILE_ATTRIBUTES to the process's own owner (%s:<mode>) or remove it", owner),
		}
	case problemNotRegular:
		return []string{"set OUTPUT_PATH to a file path inside that directory"}
	default:
		return nil
	}
}

// grantWriteCommand renders the command that makes directory path writable
// for uid: chmod if uid already owns it (only the write bit is missing),
// chown otherwise.
func (s *Syncer) grantWriteCommand(owner, path string, uid int) string {
	if info, err := os.Stat(path); err == nil {
		if fileUID, _, idsErr := fileOwnerGroup(info); idsErr == nil && fileUID == uid {
			return s.onHost("chmod u+rwx " + s.hostPath(path))
		}
	}
	return s.chownCommand(owner, path)
}

// onHost prefixes cmd with "on the Docker host: " in a container.
func (s *Syncer) onHost(cmd string) string {
	if s.InContainer {
		return "on the Docker host: " + cmd
	}
	return cmd
}

// hostPath names path for a command on the Docker host, where the mounted
// directory has a different path.
func (s *Syncer) hostPath(path string) string {
	if s.InContainer {
		return "<host path of " + path + ">"
	}
	return path
}

// chownCommand renders the chown command for path; in a container the
// command must run on the Docker host against the host path of the mount.
func (s *Syncer) chownCommand(owner, path string) string {
	return s.onHost(fmt.Sprintf("chown %s %s", owner, s.hostPath(path)))
}

// runAs suggests running websyncd as another user, with the container
// variant naming the root user because the image user is fixed.
func (s *Syncer) runAs(who string) string {
	if s.InContainer {
		return `run the container as root: user: "0:0" (compose) or --user 0:0 (docker run)`
	}
	return "run websyncd as " + who + " (for example with User= in a systemd unit)"
}

// describeIdentity renders "uid=65532 gid=65532 groups=65532", adding
// names such as "0(root)" where the user and group databases know them.
func describeIdentity(id identity) string {
	groups := make([]string, 0, len(id.groups))
	for _, g := range id.groups {
		groups = append(groups, groupName(g))
	}
	if len(groups) == 0 {
		groups = append(groups, groupName(id.gid))
	}
	return fmt.Sprintf("uid=%s gid=%s groups=%s", userName(id.uid), groupName(id.gid), strings.Join(groups, ","))
}

// describeOwner renders "path: owner=0(root):0(root) mode=drwxr-xr-x".
func describeOwner(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Sprintf("%s: %v", path, rootCause(err))
	}
	uid, gid, err := fileOwnerGroup(info)
	if err != nil {
		return fmt.Sprintf("%s: mode=%s", path, info.Mode())
	}
	return fmt.Sprintf("%s: owner=%s:%s mode=%s", path, userName(uid), groupName(gid), info.Mode())
}

// nearestExisting returns dir or its closest existing ancestor, which is
// the directory whose permissions decide whether dir can be created.
func nearestExisting(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil || !errors.Is(err, os.ErrNotExist) {
			return d
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}

// userName renders a uid as "0(root)", or as the bare number if the user
// database does not know it (common for container users).
func userName(uid int) string {
	id := strconv.Itoa(uid)
	if u, err := user.LookupId(id); err == nil && u.Username != "" {
		return id + "(" + u.Username + ")"
	}
	return id
}

// groupName renders a gid like userName renders a uid.
func groupName(gid int) string {
	id := strconv.Itoa(gid)
	if g, err := user.LookupGroupId(id); err == nil && g.Name != "" {
		return id + "(" + g.Name + ")"
	}
	return id
}
