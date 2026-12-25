package send

import (
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/emersion/go-message/mail"

	"git.sr.ht/~rjarry/aerc/lib/spool"
)

func fakeSendmail(t *testing.T, script string) (*spool.Entry, []string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	bin := filepath.Join(t.TempDir(), "sendmail")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	args, ok, err := SendmailCommand(&url.URL{Path: bin + " -i"},
		[]*mail.Address{{Address: "bob@x.example"}})
	if err != nil || !ok {
		t.Fatalf("command = %v %v (%v)", args, ok, err)
	}
	entry, err := spool.Create("drafts")
	if err != nil {
		t.Fatal(err)
	}
	return entry, args
}

func TestSendmailFailureSaysWhy(t *testing.T) {
	entry, args := fakeSendmail(t, "echo '550 no such mailbox' >&2\nexit 67\n")
	err := Run(entry, args, []byte("body\n"))
	if err == nil || !strings.Contains(err.Error(), "550 no such mailbox") {
		t.Fatalf("error = %v, want the reason from the command", err)
	}
	if entry.Status() != spool.Failed {
		t.Fatalf("status = %v, want the failure to be on disk", entry.Status())
	}
}

// The command must not depend on aerc feeding it: a killed aerc would leave it
// with half a message.
func TestSendmailReadsACompleteFile(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	t.Setenv("OUT", out)
	entry, args := fakeSendmail(t, "test -f /dev/stdin || exit 9\n"+
		"{ echo \"$@\"; cat; } >\"$OUT\"\n")
	if err := Run(entry, args, []byte("a\nb\r\n")); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out)
	if want := "-i bob@x.example\na\r\nb\r\n"; string(got) != want {
		t.Fatalf("the command got %q, want %q", got, want)
	}
	if entry.Status() != spool.Succeeded {
		t.Fatalf("status = %v, want the success to be on disk", entry.Status())
	}
}

type brokenPipe struct{ io.Writer }

func (brokenPipe) Write([]byte) (int, error) { return 0, errors.New("connection lost") }
func (brokenPipe) Close() error              { return nil }

func TestLostConnectionIsNotReportedAsSent(t *testing.T) {
	w := &crlfWriter{w: brokenPipe{}}
	_, _ = w.Write([]byte("body\n"))
	if err := w.Close(); err == nil {
		t.Fatal("a message that could not be written counts as sent")
	}
}
