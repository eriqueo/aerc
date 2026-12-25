// Package spool keeps work that must survive aerc being killed: unsent drafts
// and mail actions that have not been confirmed yet.
//
// Every entry is a directory that holds a locked file for as long as the
// process that owns it (or a child it was handed to) is alive. The kernel
// drops the lock however the owner dies, so an entry that can be locked is
// one that nobody finished.
package spool

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"git.sr.ht/~rjarry/aerc/lib/xdg"
)

const lockName = "lock"

type Entry struct {
	Dir  string
	lock *os.File
}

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
		e.lock.Close()
		os.RemoveAll(tmp)
		return nil, err
	}
	e.Dir = filepath.Join(parent, name)
	return e, nil
}

func claim(dir string) (*Entry, error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName),
		os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Entry{Dir: dir, lock: f}, nil
}

// Orphans returns the entries whose owner is gone, oldest first. They now
// belong to the caller, so two aerc instances never recover the same one.
func Orphans(kind string) []*Entry {
	names, err := os.ReadDir(root(kind))
	if err != nil {
		return nil
	}
	sort.Slice(names, func(i, j int) bool {
		return names[i].Name() < names[j].Name()
	})
	var found []*Entry
	for _, n := range names {
		if !n.IsDir() || strings.HasPrefix(n.Name(), ".") {
			continue
		}
		e, err := claim(filepath.Join(root(kind), n.Name()))
		if err == nil {
			found = append(found, e)
		}
	}
	return found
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

// Remove deletes the entry: its work is done.
func (e *Entry) Remove() error {
	err := os.RemoveAll(e.Dir)
	e.lock.Close()
	return err
}

// Release gives the entry up without deleting it.
func (e *Entry) Release() {
	e.lock.Close()
}
