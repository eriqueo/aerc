package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message/mail"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/spool"
	"git.sr.ht/~rjarry/aerc/lib/ui"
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
	if !r.MaybeSent() {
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

var msg = []byte("Subject: x\n\nbody\n")

// restart does what the next aerc does after this one was killed, and returns
// the actions that its worker got.
func (c *Composer) restart(t *testing.T) (open *Composer, notice string, actions []types.WorkerMessage) {
	t.Helper()
	old, notices := aerc, len(Notices())
	aerc = Aerc{
		accounts:   old.accounts,
		tabs:       ui.NewTabs(func(ui.Drawable) *config.UIConfig { return config.Ui }),
		statusline: &StatusLine{},
	}
	t.Cleanup(func() { aerc = old })
	c.draft.Release()
	RecoverDrafts()
	actions = c.acct.answerAll()
	if tab := aerc.tabs.Selected(); tab != nil {
		open, _ = tab.Content.(*Composer)
	}
	return open, strings.Join(Notices()[notices:], "\n"), actions
}

// answerAll plays a backend where everything works.
func (acct *AccountView) answerAll() (actions []types.WorkerMessage) {
	for {
		select {
		case a := <-acct.worker.Actions():
			actions = append(actions, a)
			acct.worker.ProcessMessage(&types.Done{Message: types.RespondTo(a)})
		case <-time.After(100 * time.Millisecond):
			return actions
		}
	}
}

func typed(t *testing.T) *Composer {
	c := openDraft(t)
	c.acct.worker.Backend = selectionBackend{}
	c.SetAnswers("parent")
	c.SetResumes("stored")
	c.editors["subject"].input.Set("Offer")
	c.saveDraft()
	return c
}

func TestMailThatWasSentBeforeTheRestartIsFinished(t *testing.T) {
	c := typed(t)
	if err := c.Deliver(msg, []string{"Sent"}, []string{"true"}, false); err != nil {
		t.Fatal(err)
	}
	open, notice, actions := c.restart(t)
	if open != nil || !strings.Contains(notice, "was sent") {
		t.Fatalf("draft open: %v, notice %q", open != nil, notice)
	}
	var did []string
	for _, a := range actions {
		switch a := a.(type) {
		case *types.AppendMessage:
			did = append(did, "copy to "+a.Destination)
		case *types.AnsweredMessages:
			did = append(did, "answered "+string(a.Uids[0]))
		case *types.DeleteMessages:
			did = append(did, "delete "+string(a.Uids[0]))
		}
	}
	if got := strings.Join(did, ", "); got != "copy to Sent, answered parent, delete stored" {
		t.Fatalf("did %q", got)
	}
	if left := spool.Orphans(draftKind); len(left) != 0 {
		t.Fatal("the draft comes back at the next start")
	}
}

func TestMailThatFailedBeforeTheRestartIsOpen(t *testing.T) {
	c := typed(t)
	if err := c.Deliver(msg, nil, []string{"sh", "-c", "echo 550 no; exit 1"}, false); err == nil {
		t.Fatal("no error")
	}
	open, notice, _ := c.restart(t)
	if open == nil || !strings.Contains(notice, "NOT sent: 550 no") {
		t.Fatalf("draft open: %v, notice %q", open != nil, notice)
	}
	if open.MaybeSent() {
		t.Fatal("a mail that certainly failed asks for confirmation")
	}
}

func TestMailWithUnknownResultSaysSo(t *testing.T) {
	c := typed(t)
	if err := c.Deliver(msg, nil, []string{"sh", "-c", "kill -9 $PPID"}, false); err == nil {
		t.Fatal("no error")
	}
	open, notice, _ := c.restart(t)
	if open == nil || !strings.Contains(notice, "Check Sent") || !open.MaybeSent() {
		t.Fatalf("draft open: %v, notice %q", open != nil, notice)
	}
}

// The stored copy of a recalled draft would be sent a second time later.
func TestRecoveredDraftReplacesTheStoredOne(t *testing.T) {
	open, _, _ := typed(t).restart(t)
	if open == nil {
		t.Fatal("not recovered")
	}
	open.SetSent("")
	open.Close()
	var deleted, answered bool
	for _, a := range open.acct.answerAll() {
		switch a := a.(type) {
		case *types.DeleteMessages:
			deleted = a.Uids[0] == "stored"
		case *types.AnsweredMessages:
			answered = a.Uids[0] == "parent"
		}
	}
	if !deleted || !answered {
		t.Fatalf("stored draft deleted: %v, parent answered: %v", deleted, answered)
	}
}

func TestDiskThatFillsUpWhileTypingIsNoticedOnce(t *testing.T) {
	c := openDraft(t)
	if err := os.Chmod(c.draft.Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(c.draft.Dir, 0o700) })
	old := len(Notices())
	for range 3 {
		c.draftChecked = time.Time{}
		c.saveDraft() // what a draw does, nothing but the text changed
	}
	if got := len(Notices()) - old; got != 1 {
		t.Fatalf("%d notices, want 1", got)
	}
}

// A sender that was killed by a signal may have delivered the mail before.
func TestKilledSenderIsNotAFailure(t *testing.T) {
	c := typed(t)
	err := c.Deliver(msg, nil, []string{"sh", "-c", "kill -9 $$"}, false)
	if !errors.Is(err, spool.ErrUnknown) {
		t.Fatalf("err = %v, want ErrUnknown", err)
	}
	// It is sent again, and that attempt fails for certain.
	c.SetSending(true)
	if err := c.Deliver(msg, nil, []string{"false"}, false); err == nil {
		t.Fatal("no error")
	}
	open, _, _ := c.restart(t)
	if open == nil || !open.MaybeSent() {
		t.Fatal("the first attempt is forgotten")
	}
}

func TestMailIsNotSentWithoutARecord(t *testing.T) {
	c := typed(t)
	if err := os.Chmod(c.draft.Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(c.draft.Dir, 0o700) })
	sent := filepath.Join(t.TempDir(), "sent")
	if err := c.Deliver(msg, nil, []string{"touch", sent}, false); !errors.Is(err, spool.ErrNotStarted) {
		t.Fatalf("err = %v, want ErrNotStarted", err)
	}
	if _, err := os.Stat(sent); err == nil {
		t.Fatal("sent without asking")
	}
	if err := c.Deliver(msg, nil, []string{"touch", sent}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sent); err != nil {
		t.Fatal("not sent although the user wants it")
	}
}

func TestStoredDraftIsOpenOnlyOnce(t *testing.T) {
	c := typed(t)
	c.restart(t)
	acct := c.acct
	if open, _ := SelectDraft(acct, "other"); open {
		t.Fatal("another draft is not open")
	}
	NewTab(&StatusLine{}, "list")
	open, err := SelectDraft(acct, "stored")
	if !open || err != nil {
		t.Fatalf("open = %v (%v), want the recovered tab", open, err)
	}
	r, ok := aerc.SelectedTabContent().(*Composer)
	if !ok {
		t.Fatal("the tab was not selected")
	}
	aerc.RemoveTab(r, false) // what :send does
	if open, err := SelectDraft(acct, "stored"); !open || err == nil {
		t.Fatalf("open = %v (%v), want to hear that it is being sent", open, err)
	}
	r.Close()
	if open, _ := SelectDraft(acct, "stored"); open {
		t.Fatal("a closed draft cannot be opened again")
	}
}
