// Package runner holds what the runners share (docs/design.md, sections 6.5 and 6.6): the commands of a kind and
// their templates, the limits of a unit, and the transient systemd unit that runs a server, a sidecar or a build. The
// runner itself is internal/remote's Agent. The runner on the gateway's host is a shared Agent, which dials the
// gateway's unix socket.
package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/logtext"
)

// Signals that a runner may send to a unit.
var Signals = []string{"TERM", "KILL"}

// Slice is the systemd slice of every unit that the runner starts. The NixOS module sets its total limits, so all
// the units together cannot take the whole machine.
const Slice = "switchboard.slice"

// CgroupRoot is the cgroup folder of the units that the runner starts: the folder of Slice.
var CgroupRoot = filepath.Join("/sys/fs/cgroup", Slice)

// SessionUnit is the unit of a session's server.
func SessionUnit(session string) string {
	return "switchboard-" + strings.ToLower(session) + ".service"
}

// SidecarUnit is the unit of a session's sidecar.
func SidecarUnit(session, name string) string {
	return "switchboard-sidecar-" + strings.ToLower(session) + "-" + name + ".service"
}

// BuildUnit is the unit of a build.
func BuildUnit(id string) string { return "switchboard-build-" + strings.ToLower(id) + ".service" }

// SocketDir is the folder of a session's sidecar sockets in the state folder. The runner binds it into each unit of
// the session, so the server and the sidecars reach the sockets. It is short, because a socket's path must fit in
// maxSocketPath: a session's own folder holds the project's name and can be too long.
func SocketDir(stateDir, session string) string { return filepath.Join(stateDir, "sock", session) }

// BuildDir is the folder of a build in a project's folder. Only the build unit may write it.
func BuildDir(projectDir, id string) string { return filepath.Join(projectDir, "cache", ".build", id) }

// Clean reports whether p is an absolute path in its shortest form, on one line.
func Clean(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.ContainsAny(p, "\n\x00")
}

// RealDir refuses a path that is not a folder in base, or that goes through a symlink. It reads each part of the path
// through an os.Root of base, so no part can lead out of base.
func RealDir(base, path string) error {
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") || !Clean(path) {
		return fmt.Errorf("folder %s is not inside %s", path, base)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("folder: %w", err)
	}
	defer func() { _ = root.Close() }()
	part := ""
	for name := range strings.SplitSeq(rel, "/") {
		part = filepath.Join(part, name)
		fi, err := root.Lstat(part)
		switch {
		case err != nil:
			return fmt.Errorf("folder: %w", err)
		case fi.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("folder %s goes through a symlink", path)
		case !fi.IsDir():
			return fmt.Errorf("%s is not a folder", path)
		}
	}
	return nil
}

// Lockable gives the locked paths that are in the working folder. The unit gets them as ReadOnlyPaths: systemd
// resolves each one in the unit's own view, after it has bound the session folder in, and only takes write access
// away there. So a link that a unit of the session plants in a locked path cannot bring another folder into view,
// whenever it swaps it in. systemd reads ReadOnlyPaths as a list: it splits it at white space, and reads quotes and
// backslashes. A path with one of these, or with ":", is left out.
func Lockable(log *slog.Logger, work string, paths []string) []string {
	var out []string
	for _, p := range paths {
		switch {
		case !strings.HasPrefix(p, work+"/"):
			log.Warn("a locked path is outside the working folder", "path", logtext.Clean(p))
		case strings.ContainsAny(p, " \t\r:\"'\\"):
			log.Warn("a locked path has a character that systemd reads in a list of paths", "path", logtext.Clean(p))
		default:
			out = append(out, p)
		}
	}
	return out
}

// UnitSpec is what a unit gets.
type UnitSpec struct {
	Unit, User, Group string
	// Description is the unit's text in systemd.
	Description                   string
	Limits                        Limits
	StateDir, SessionDir, Workdir string
	// ReadOnly are folders of the state folder bound in read only, such as the samples.
	ReadOnly []string
	// Locked are paths in the unit's view that it gets read only, such as the units that the session does not hold.
	Locked []string
	// Writable are more folders bound in writable, such as the session's socket folder.
	Writable []string
	// Tmp, when set, is bound at /tmp and /var/tmp in place of a private /tmp, so the units of a session share it.
	Tmp          string
	Grace        time.Duration
	Env, Command []string
	// Build runs the unit with --wait in place of --pipe, and gives it no network but loopback.
	Build bool
	// Init, when set, is the switchboard binary: the unit runs Command under "<Init> init --", as PID 1 of its PID
	// namespace, so that a command without a SIGTERM handler still stops.
	Init string
}

// privateTmp gives a unit a /tmp of its own. A unit with a shared /tmp gets the session's folder in its place.
const privateTmp = "PrivateTmp=yes"

// hardening is the sandbox of every unit. The units of all sessions may run as one user. ProtectProc=invisible hides
// only the processes of other users, and a process may open /proc/<pid>/root of a process of its own user, which
// leads into that unit's folders. So PrivatePIDs gives each unit a PID namespace and a /proc of its own. The unit's
// first process is then PID 1 of its namespace, which gets only the signals that it has a handler for. So UnitSpec.Init
// runs the command under Init, which passes SIGTERM on.
var hardening = []string{
	"NoNewPrivileges=yes", "ProtectSystem=strict", "ProtectHome=yes", privateTmp, "PrivateDevices=yes",
	"ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes", "ProtectControlGroups=yes",
	"ProtectClock=yes", "ProtectHostname=yes", "ProtectProc=invisible", "ProcSubset=pid", "PrivatePIDs=yes", "RestrictSUIDSGID=yes",
	"RestrictRealtime=yes", "RestrictNamespaces=yes", "LockPersonality=yes", "SystemCallArchitectures=native",
	"CapabilityBoundingSet=", "AmbientCapabilities=", "UMask=0007", "KillMode=control-group",
}

// UnitArgs gives the arguments of systemd-run for a unit. The state folder is an empty tmpfs in the unit, with the
// session folder bound in, writable, and the read-only folders bound in when they exist. systemd leaves a $ in the
// command as it is: a value of a template, such as a sample's name, may hold one.
func UnitArgs(u UnitSpec) []string {
	args := []string{
		"--pipe", "--quiet", "--collect", "--expand-environment=no", "--service-type=exec", "--unit=" + u.Unit, "--slice=" + Slice,
		"--description=" + u.Description,
		"--working-directory=" + u.Workdir,
		"--property=User=" + u.User, "--property=Group=" + u.Group,
		"--property=TemporaryFileSystem=" + u.StateDir, "--property=BindPaths=" + u.SessionDir,
		"--property=ReadWritePaths=" + u.SessionDir,
	}
	for _, p := range u.Writable {
		args = append(args, "--property=BindPaths="+p, "--property=ReadWritePaths="+p)
	}
	for _, p := range u.ReadOnly {
		args = append(args, "--property=BindReadOnlyPaths=-"+p)
	}
	for _, p := range u.Locked {
		args = append(args, "--property=ReadOnlyPaths=-"+p)
	}
	for _, h := range hardening {
		if h == privateTmp && u.Tmp != "" {
			args = append(args, "--property=BindPaths="+u.Tmp+":/tmp", "--property=BindPaths="+u.Tmp+":/var/tmp")
			continue
		}
		args = append(args, "--property="+h)
	}
	if u.Build {
		args[0] = "--wait"
		args = append(args, "--property=PrivateNetwork=yes")
	}
	if u.Limits.MemoryMax > 0 {
		args = append(args, "--property=MemoryMax="+strconv.FormatInt(u.Limits.MemoryMax, 10))
	}
	if u.Limits.TasksMax > 0 {
		args = append(args, "--property=TasksMax="+strconv.FormatInt(u.Limits.TasksMax, 10))
	}
	if u.Grace > 0 {
		args = append(args, "--property=TimeoutStopSec="+strconv.FormatInt(int64(u.Grace/time.Millisecond), 10)+"ms")
	}
	for _, kv := range slices.Sorted(slices.Values(u.Env)) {
		args = append(args, "--setenv="+kv)
	}
	args = append(args, "--")
	if u.Init != "" {
		args = append(args, u.Init, InitCommand, "--")
	}
	return append(args, u.Command...)
}

// Systemctl runs the systemctl at path, and gives its output in its error. The caller checks the unit: one that the
// runner started, after "--".
func Systemctl(path string, args ...string) error {
	// The verb is the caller's own, and the unit one that the runner started. It returns at once.
	out, err := guard.Detached(os.Environ(), path, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// binding holds one bind at a time, from the freeze of the slice to its thaw.
var binding sync.Mutex

// Bind makes path read only in each of the live units, or writable again, with systemctl bind. The path must be in
// dir, the units' session folder, and must not be a link: systemd follows a link, so a server could plant one to see
// another folder. A path that is not there has nothing to protect.
//
// systemd reads the path again after the check. A unit of the session could swap in a link between the two and get
// another folder bound in. So Bind freezes every unit of the slice first, and checks only when systemd says that they
// are frozen: no unit runs from the check until the bind is in place. A unit that starts in the meantime starts
// frozen, as its cgroup is in the slice.
func Bind(log *slog.Logger, systemctl string, units []string, dir, path string, readOnly bool) error {
	if !Clean(path) || !strings.HasPrefix(path, dir+"/") {
		return fmt.Errorf("path %s is not a clean path inside the session's folder", path)
	}
	binding.Lock()
	defer binding.Unlock()
	defer func() {
		if err := Systemctl(systemctl, "thaw", "--", Slice); err != nil {
			log.Error("cannot thaw the units", "error", err.Error())
		}
	}()
	if err := freeze(systemctl, Slice); err != nil {
		return err
	}
	switch resolved, err := filepath.EvalSymlinks(path); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case resolved != path:
		return fmt.Errorf("path %s is a link, or is under one", path)
	}
	args := []string{"bind"}
	if readOnly {
		args = append(args, "--read-only")
	}
	var errs []error
	for _, u := range units {
		errs = append(errs, Systemctl(systemctl, append(args, "--", u, path, path)...))
	}
	return errors.Join(errs...)
}

// Pause freezes a unit, and returns once systemd says that it is frozen. Resume thaws it. Both take the lock of the
// binds: systemd does not thaw a unit while its slice is frozen, and Bind thaws only what it froze.
func Pause(systemctl, unit string) error {
	binding.Lock()
	defer binding.Unlock()
	return freeze(systemctl, unit)
}

// Resume thaws a unit that Pause froze.
func Resume(systemctl, unit string) error {
	binding.Lock()
	defer binding.Unlock()
	return Systemctl(systemctl, "thaw", "--", unit)
}

// freeze freezes a unit, or the units of a slice, and checks that systemd has frozen them all. systemd does nothing, and
// answers that it has worked, when a unit cannot be frozen.
func freeze(systemctl, unit string) error {
	if err := Systemctl(systemctl, "freeze", "--", unit); err != nil {
		return err
	}
	state, err := freezerState(systemctl, unit)
	if err != nil {
		return err
	}
	if state != "frozen" {
		return fmt.Errorf("%s is %q, not frozen", unit, state)
	}
	return nil
}

func freezerState(systemctl, unit string) (string, error) {
	// The runner's own arguments. It returns at once.
	out, err := guard.Detached(os.Environ(), systemctl, "show", "--property=FreezerState", "--value", "--", unit).Output()
	if err != nil {
		return "", fmt.Errorf("the freezer state of %s: %w", unit, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// ThawSlice lets the units of the slice go on when a runner died during a Bind.
func ThawSlice(systemctl string) error {
	state, err := freezerState(systemctl, Slice)
	if err != nil || state == "running" || state == "" {
		return err
	}
	return Systemctl(systemctl, "thaw", "--", Slice)
}
