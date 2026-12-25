// Package spool keeps work that must survive aerc being killed: unsent drafts
// and mail actions that have not been confirmed yet.
//
// Every entry is a directory that holds a locked file for as long as the
// process that owns it (or a child it was handed to) is alive. The kernel
// drops the lock however the owner dies, so an entry that can be locked is
// one that nobody finished.
package spool

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"git.sr.ht/~rjarry/aerc/lib/log"
	"git.sr.ht/~rjarry/aerc/lib/xdg"
)

const (
	lockName  = "lock"
	ownerName = "owner"
)

type Entry struct {
	Dir  string
	lock *os.File
	// Also locked, but no child inherits it: tells whether aerc is alive.
	owner *os.File
}

// How Run can fail other than by a command that says that it failed.
var (
	ErrNotStarted = errors.New("not started")
	// ErrUnknown means that the command may have done its work.
	ErrUnknown = errors.New("nobody knows whether it worked")
)

func root(kind string) string {
	return xdg.StatePath("aerc", kind)
}

// Create makes a new locked entry of the given kind.
func Create(kind string) (*Entry, error) {
	return create(root(kind))
}

// CreateTemp makes an entry in the temporary directory, for when the state
// directory cannot be written. Orphans never finds it.
func CreateTemp() (*Entry, error) {
	return create(os.TempDir())
}

func create(parent string) (*Entry, error) {
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	// The dot hides the entry from Orphans until it is locked.
	tmp, err := os.MkdirTemp(parent, ".new-")
	if err != nil {
		return nil, err
	}
	e, err := claim(tmp)
	if err != nil {
		os.RemoveAll(tmp)
		return nil, err
	}
	// Names sort by creation time.
	name := strconv.FormatInt(time.Now().UnixNano(), 10) +
		"-" + strings.TrimPrefix(filepath.Base(tmp), ".new-")
	if err := os.Rename(tmp, filepath.Join(parent, name)); err != nil {
		e.Release()
		os.RemoveAll(tmp)
		return nil, err
	}
	e.Dir = filepath.Join(parent, name)
	return e, nil
}

func claim(dir string) (*Entry, error) {
	return lock(dir, syscall.LOCK_NB)
}

func lock(dir string, how int) (*Entry, error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName),
		os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|how)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err == nil {
		// Whoever held it may have finished and deleted the entry.
		_, err = os.Stat(f.Name())
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	e := &Entry{Dir: dir, lock: f}
	// Free by now, but for someone who looks at it. See aercIsAlive.
	if e.owner, err = os.OpenFile(e.Path(ownerName), os.O_RDWR|os.O_CREATE, 0o600); err == nil {
		err = syscall.Flock(int(e.owner.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		log.Warnf("%s: %v", dir, err)
	}
	return e, nil
}

// aercIsAlive tells whether the aerc that has the entry open still runs.
func aercIsAlive(dir string) bool {
	f, err := os.Open(filepath.Join(dir, ownerName))
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB),
		syscall.EWOULDBLOCK)
}

// Orphans returns the entries whose owner is gone, oldest first. They now
// belong to the caller, so two aerc instances never recover the same one.
func Orphans(kind string) []*Entry {
	found, _ := scan(kind)
	return found
}

// Recover returns what Orphans does. An entry whose command is still running,
// maybe without its aerc, is handed to later if it ends and nobody finishes the
// entry. later runs in its own goroutine. busy is the number of such entries
// whose aerc is gone: a living one deals with the result itself.
// What another aerc has open and has not started stays with that aerc.
func Recover(kind string, later func(*Entry)) (found []*Entry, busy int) {
	found, owned := scan(kind)
	for _, dir := range owned {
		if (&Entry{Dir: dir}).Status() != Unknown {
			continue
		}
		if !aercIsAlive(dir) {
			busy++
		}
		go func() {
			defer log.PanicHandler()
			if e, err := lock(dir, 0); err == nil {
				later(e)
			}
		}()
	}
	return found, busy
}

func scan(kind string) (found []*Entry, owned []string) {
	names, err := os.ReadDir(root(kind))
	if err != nil {
		return nil, nil
	}
	sort.Slice(names, func(i, j int) bool {
		return names[i].Name() < names[j].Name()
	})
	for _, n := range names {
		if !n.IsDir() || strings.HasPrefix(n.Name(), ".") {
			continue
		}
		dir := filepath.Join(root(kind), n.Name())
		e, err := claim(dir)
		if err == nil {
			found = append(found, e)
		} else if errors.Is(err, syscall.EWOULDBLOCK) {
			owned = append(owned, dir)
		}
	}
	return found, owned
}

// ID names the entry.
func (e *Entry) ID() string {
	return filepath.Base(e.Dir)
}

// Path returns the path of a file inside the entry.
func (e *Entry) Path(name string) string {
	return filepath.Join(e.Dir, name)
}

// Lock returns the open lock file. A child process that inherits it keeps the
// entry owned after aerc is gone.
func (e *Entry) Lock() *os.File {
	return e.lock
}

// Write replaces a file of the entry. A crash leaves the old or the new
// content, never a part of it.
func (e *Entry) Write(name string, data []byte) error {
	tmp := e.Path("." + name + ".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, e.Path(name))
}

func (e *Entry) Read(name string) ([]byte, error) {
	return os.ReadFile(e.Path(name))
}

// Status tells how the command given to Run went.
type Status int

const (
	NotStarted Status = iota
	Unknown           // started, but nobody saw the end
	Succeeded
	Failed
)

// The shell records start and end, so that the next aerc knows how it went even
// if this one is gone by then.
const runScript = `dir=$1; shift; : >"$dir/started" || exit
"$@"; rc=$?
echo $rc >"$dir/.exit.tmp" && mv "$dir/.exit.tmp" "$dir/exit"; exit $rc`

// Run executes a command that must finish even if aerc does not. It reads the
// file "input" of the entry, which has to be complete by now, and keeps the
// entry owned until it ends. An exit status from 128 to 254 says that the result
// is unknown; a shell reports a command that was killed like that.
func (e *Entry) Run(env []string, args ...string) (output string, err error) {
	cmd := exec.Command("sh", append([]string{"-c", runScript, "aerc", e.Dir}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	// Closing the terminal must not stop it halfway.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{e.lock}
	if err := e.connect(cmd); err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	defer cmd.Stdin.(*os.File).Close()
	defer cmd.Stdout.(*os.File).Close()
	if err = cmd.Run(); err == nil {
		return e.Output(), nil
	}
	var exit *exec.ExitError
	switch {
	case e.Status() == NotStarted:
		err = fmt.Errorf("%w: %w", ErrNotStarted, err)
	case errors.As(err, &exit) && isUnknown(exit.ExitCode()):
		err = fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	return e.Output(), err
}

func (e *Entry) connect(cmd *exec.Cmd) error {
	// Forget an earlier attempt. "started" first: without it nothing counts.
	for _, name := range []string{"started", "exit"} {
		if err := os.Remove(e.Path(name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	in, err := os.Open(e.Path("input"))
	if err != nil {
		return err
	}
	out, err := os.Create(e.Path("output"))
	if err != nil {
		in.Close()
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, out
	return nil
}

// isUnknown judges an exit status. -1 is a signal.
func isUnknown(status int) bool {
	return status < 0 || status >= 128 && status < 255
}

// Output returns what the command printed.
func (e *Entry) Output() string {
	text, _ := e.Read("output")
	return strings.TrimSpace(string(text))
}

func (e *Entry) Status() Status {
	exit, err := e.Read("exit")
	switch _, started := os.Stat(e.Path("started")); {
	case started != nil:
		return NotStarted
	case err != nil:
		return Unknown
	}
	switch rc, err := strconv.Atoi(strings.TrimSpace(string(exit))); {
	case err != nil, isUnknown(rc):
		return Unknown
	case rc == 0:
		return Succeeded
	}
	return Failed
}

// Remove deletes the entry: its work is done.
func (e *Entry) Remove() error {
	err := os.RemoveAll(e.Dir)
	e.Release()
	return err
}

// Release gives the entry up without deleting it.
func (e *Entry) Release() {
	e.owner.Close() // nil is fine
	e.lock.Close()
}
