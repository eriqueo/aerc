package spool

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestOrphansFindsOnlyAbandonedWork(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := Create("drafts")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Write("text", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if found := Orphans("drafts"); len(found) != 0 {
		t.Fatal("took a draft that is still open in another aerc")
	}
	e.Release() // what the kernel does when the owner dies
	found := Orphans("drafts")
	if len(found) != 1 {
		t.Fatalf("found %d abandoned drafts, want 1", len(found))
	}
	if text, _ := found[0].Read("text"); string(text) != "hello" {
		t.Fatalf("text = %q", text)
	}
	if again := Orphans("drafts"); len(again) != 0 {
		t.Fatal("two aercs recovered the same draft")
	}
	if err := found[0].Remove(); err != nil {
		t.Fatal(err)
	}
	if left := Orphans("drafts"); len(left) != 0 {
		t.Fatal("finished draft came back")
	}
}

// An action keeps running after aerc is gone. It is not lost while it runs.
func TestChildKeepsEntryOwned(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := Create("actions")
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("sleep", "60")
	child.ExtraFiles = append(child.ExtraFiles, e.Lock())
	if err := child.Start(); err != nil {
		t.Skip(err)
	}
	e.Release()
	running := len(Orphans("actions"))
	_ = child.Process.Kill()
	_ = child.Wait()
	if running != 0 {
		t.Fatal("a running action was reported as lost")
	}
	if ended := len(Orphans("actions")); ended != 1 {
		t.Fatalf("%d actions found after the child ended, want 1", ended)
	}
}

// An action that outlived its aerc fails while the next aerc is running.
func TestRunningWorkIsHandedOverWhenItFails(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := Create("actions")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Write("input", nil); err != nil {
		t.Fatal(err)
	}
	gate := e.Path("gate")
	ran := make(chan error, 1)
	go func() {
		_, err := e.Run(nil, "sh", "-c",
			"while ! test -e "+gate+"; do sleep .01; done; echo reason; exit 3")
		ran <- err
	}()
	for i := 0; e.Status() == NotStarted && i < 500; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	e.Release() // aerc is killed, the command is not
	later := make(chan *Entry, 1)
	left, busy := Recover("actions", func(e *Entry) { later <- e })
	if len(left) != 0 || busy != 1 {
		t.Fatalf("left=%d busy=%d, want one that still runs", len(left), busy)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-later:
		if e.Status() != Failed || e.Output() != "reason" {
			t.Fatalf("status %v, output %q", e.Status(), e.Output())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nobody was told that it failed")
	}
	if err := <-ran; err == nil {
		t.Fatal("the owner did not see the failure")
	}
}

func TestStatus(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := Create("drafts")
	if err != nil {
		t.Fatal(err)
	}
	if e.Status() != NotStarted {
		t.Fatal("started without a command")
	}
	if err := e.Write("input", nil); err != nil {
		t.Fatal(err)
	}
	// The command and the shell that watches it are killed: nobody knows.
	if _, err := e.Run(nil, "sh", "-c", "kill -9 $PPID"); err == nil || e.Status() != Unknown {
		t.Fatalf("status %v (%v), want unknown", e.Status(), err)
	}
	if _, err := e.Run(nil, "true"); err != nil || e.Status() != Succeeded {
		t.Fatalf("status %v (%v), want success", e.Status(), err)
	}
}

// The other aerc may be forgotten in a background session. When this one
// restarts after a crash, it must get its own draft back.
func TestDraftOpenInAnotherAercIsNotWatched(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := Create("drafts")
	if err != nil {
		t.Fatal(err)
	}
	taken := make(chan *Entry, 1)
	if left, busy := Recover("drafts", func(e *Entry) { taken <- e }); len(left) != 0 || busy != 0 {
		t.Fatalf("left=%d busy=%d", len(left), busy)
	}
	e.Release() // killed
	select {
	case <-taken:
		t.Fatal("the other aerc took the draft")
	case <-time.After(50 * time.Millisecond):
	}
	if left := Orphans("drafts"); len(left) != 1 {
		t.Fatalf("%d drafts after the restart, want 1", len(left))
	}
}

// A shell says 128 plus the signal when its command was killed: a sender may
// have delivered the mail by then.
func TestKilledCommandIsUnknown(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := Create("drafts")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Write("input", nil); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		command string
		want    Status
		unknown bool
	}{
		{"kill -9 $$", Unknown, true},
		{"kill -9 $PPID", Unknown, true}, // the shell that watches it
		{"exit 128", Unknown, true},
		{"exit 75", Failed, false},
		{"exit 255", Failed, false}, // ssh
	} {
		_, err := e.Run(nil, "sh", "-c", test.command)
		if e.Status() != test.want || err == nil || errors.Is(err, ErrUnknown) != test.unknown {
			t.Errorf("%s: status %v (%v)", test.command, e.Status(), err)
		}
	}
}

func TestNothingRunsWithoutARecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := Create("drafts")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Write("input", nil); err != nil {
		t.Fatal(err)
	}
	_, _ = e.Run(nil, "sh", "-c", "kill -9 $$") // leaves a record behind
	if err := os.Chmod(e.Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(e.Dir, 0o700) }()
	ran := filepath.Join(t.TempDir(), "ran")
	if _, err := e.Run(nil, "touch", ran); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("err = %v, want ErrNotStarted", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("it ran, but the next aerc would not know")
	}
}

// Its aerc removes the entry when it is done, nobody hands over a result.
func TestWorkOfALivingAercIsNotAnnounced(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := Create("drafts")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Write("started", nil); err != nil {
		t.Fatal(err)
	}
	if left, busy := Recover("drafts", func(*Entry) {}); len(left) != 0 || busy != 0 {
		t.Fatalf("left=%d busy=%d, want nothing to wait for", len(left), busy)
	}
	e.owner.Close() // aerc is killed, its command is not
	if left, busy := Recover("drafts", func(*Entry) {}); len(left) != 0 || busy != 1 {
		t.Fatalf("left=%d busy=%d, want one to wait for", len(left), busy)
	}
}
