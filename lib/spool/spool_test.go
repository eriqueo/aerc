package spool

import (
	"os/exec"
	"testing"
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
