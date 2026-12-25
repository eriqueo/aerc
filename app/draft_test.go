package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/emersion/go-message/mail"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/spool"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

type noDirs struct{ DirectoryLister }

func (noDirs) Selected() string                     { return "inbox" }
func (noDirs) SelectedDirectory() *models.Directory { return nil }
func (noDirs) UiConfig(string) *config.UIConfig     { return config.Ui }

func openDraft(t *testing.T) *Composer {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	config.Ui.StyleSetName, config.Ui.StyleSetDirs = "default", []string{"../stylesets"}
	if err := config.Ui.LoadStyle(); err != nil {
		t.Fatal(err)
	}
	config.Compose.HeaderLayout = [][]string{{"To", "From"}, {"Subject"}}
	acct := &AccountView{
		acct: &config.AccountConfig{
			Name: "unified", From: &mail.Address{Address: "me@x.example"},
		},
		dirlist: noDirs{}, worker: types.NewWorker("test"),
	}
	old := aerc.accounts
	aerc.accounts = map[string]*AccountView{"unified": acct}
	t.Cleanup(func() { aerc.accounts = old })

	entry, err := spool.Create(draftKind)
	if err != nil {
		t.Fatal(err)
	}
	email, err := os.Create(entry.Path(draftBody))
	if err != nil {
		t.Fatal(err)
	}
	c := &Composer{acct: acct, header: new(mail.Header), email: email, draft: entry}
	if err := c.setupFor(acct); err != nil {
		t.Fatal(err)
	}
	c.saveDraft()
	return c
}

// recover does what the next aerc does after this one was killed.
func (c *Composer) killAndRecover(t *testing.T) (*Composer, error) {
	t.Helper()
	c.draft.Release()
	left := spool.Orphans(draftKind)
	if len(left) != 1 {
		t.Fatalf("%d drafts left behind, want 1", len(left))
	}
	return recoverComposer(left[0])
}

func TestKilledDraftComesBackWhole(t *testing.T) {
	c := openDraft(t)
	c.editors["to"].input.Set("Bob <bob@x.example>")
	c.editors["subject"].input.Set("Fließen")
	if _, err := c.email.WriteString("typed text\n"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "plan.pdf")
	c.attachments = append(c.attachments, lib.NewFileAttachment(file))
	part, err := lib.NewPart("image/png", nil, strings.NewReader("PNGDATA"))
	if err != nil {
		t.Fatal(err)
	}
	c.attachments = append(c.attachments, lib.NewPartAttachment(part, "photo.png"))
	c.saveDraft()

	r, err := c.killAndRecover(t)
	if err != nil {
		t.Fatal(err)
	}
	to, err := r.header.AddressList("to")
	if err != nil || len(to) != 1 || to[0].Address != "bob@x.example" {
		t.Errorf("to = %v (%v)", to, err)
	}
	if s, _ := r.header.Subject(); s != "Fließen" {
		t.Errorf("subject = %q", s)
	}
	if body, err := r.GetBody(); err != nil || !strings.Contains(body.String(), "typed text") {
		t.Errorf("body = %v (%v)", body, err)
	}
	if len(r.attachments) != 2 || r.attachments[0].Name() != file {
		t.Fatalf("attachments = %v", r.attachments)
	}
	forwarded, ok := r.attachments[1].(*lib.PartAttachment)
	if !ok || string(forwarded.Part().Data) != "PNGDATA" || forwarded.Name() != "photo.png" {
		t.Errorf("forwarded attachment = %v", r.attachments[1])
	}
}

func TestUntouchedComposerIsNotRecovered(t *testing.T) {
	c := openDraft(t)
	if _, err := c.killAndRecover(t); !errors.Is(err, errPristine) {
		t.Fatalf("err = %v, want an empty composer to be dropped", err)
	}
}

func TestDraftKilledWhileSendingSaysSo(t *testing.T) {
	c := openDraft(t)
	c.SetSending(true)
	r, err := c.killAndRecover(t)
	if err != nil {
		t.Fatal(err)
	}
	if !r.wasSending {
		t.Fatal("a draft that may have been sent looks like one that was not")
	}
}

// One line over 64K used to end the message silently at that line.
func TestLongLineIsNotCutOff(t *testing.T) {
	c := openDraft(t)
	line := strings.Repeat("x", 100_000)
	if err := c.setContents(strings.NewReader(line + "\nend\n")); err != nil {
		t.Fatal(err)
	}
	body, err := c.GetBody()
	if err != nil || !strings.Contains(body.String(), line) ||
		!strings.Contains(body.String(), "end") {
		t.Fatalf("body has %d bytes (%v), want all of it", body.Len(), err)
	}
}

func TestUnwritableStateDirectoryDoesNotStopAMail(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", blocked)
	t.Setenv("TMPDIR", t.TempDir())
	entry, unprotected, err := newDraftEntry()
	if err != nil {
		t.Fatal(err)
	}
	defer entry.Remove()
	if err := entry.Write(draftBody, []byte("text")); err != nil || !unprotected {
		t.Fatalf("unprotected = %v, %v", unprotected, err)
	}
	if !pendingNotices.dismiss() {
		t.Fatal("nobody was told that the draft is not protected")
	}
}
