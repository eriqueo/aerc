//go:build notmuch
// +build notmuch

package notmuch

import (
	"os"
	"path/filepath"
	"testing"
)

// A message that a sync or a sent draft removed is still on screen for a
// moment, so aerc looks it up. notmuch answers "success, NULL".
func TestFindMessageByIDAfterRemoval(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, "config")
	if err := os.WriteFile(conf, []byte("[database]\npath="+root+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := &Database{Path: root, Config: conf}
	if err := db.Create(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	file := filepath.Join(root, "mail")
	mail := "From: a@x.example\nMessage-ID: <gone@x.example>\nSubject: s\n\nbody\n"
	if err := os.WriteFile(file, []byte(mail), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.IndexFile(file); err != nil {
		t.Fatal(err)
	}
	msg, err := db.FindMessageByID("gone@x.example")
	if err != nil || msg.Filename() != file {
		t.Fatalf("indexed message not found: %v", err)
	}
	if err := db.RemoveFile(file); err != nil {
		t.Fatal(err)
	}
	if msg, err := db.FindMessageByID("gone@x.example"); err == nil {
		t.Fatalf("removed message returned without an error; filename %q", msg.Filename())
	}
}
