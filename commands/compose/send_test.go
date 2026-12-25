package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message/mail"

	"git.sr.ht/~rjarry/aerc/app"
	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib/templates"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/handlers"
	"git.sr.ht/~rjarry/aerc/worker/types"
	"git.sr.ht/~rockorager/vaxis"
)

type idleBackend struct{}

func (idleBackend) Run()                               {}
func (idleBackend) Capabilities() *models.Capabilities { return &models.Capabilities{} }
func (idleBackend) PathSeparator() string              { return "/" }

// openMail starts aerc with a finished mail in a tab. The outgoing command is a
// script that appends to the returned file and then runs the given line.
func openMail(t *testing.T, sender string) (c *app.Composer, sent, state string) {
	t.Helper()
	dir := t.TempDir()
	sent, state = filepath.Join(dir, "sent"), filepath.Join(dir, "state")
	t.Setenv("XDG_STATE_HOME", state)
	bin := filepath.Join(dir, "send")
	err := os.WriteFile(bin, []byte("#!/bin/sh\necho one >>"+sent+"\n"+sender+"\n"), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	handlers.RegisterWorkerFactory("idle", func(*types.Worker) (types.Backend, error) {
		return idleBackend{}, nil
	})
	config.Ui.StyleSetName, config.Ui.StyleSetDirs = "default", []string{"../../stylesets"}
	if err := config.Ui.LoadStyle(); err != nil {
		t.Fatal(err)
	}
	title, err := templates.ParseTemplate("title", "mail")
	if err != nil {
		t.Fatal(err)
	}
	config.Ui.TabTitleAccount = title
	config.Compose.HeaderLayout = [][]string{{"To"}, {"Subject"}}
	config.Compose.Editor = "true"
	conf := &config.AccountConfig{
		Name: "mail", Source: "idle://", From: &mail.Address{Address: "me@x.example"},
		Outgoing: config.RemoteConfig{Value: bin},
	}
	config.Accounts = []*config.AccountConfig{conf}
	t.Cleanup(func() { config.Accounts = nil })
	app.Init(nil, nil, nil, nil, nil)
	acct, err := app.Account("mail")
	if err != nil {
		t.Fatal(err)
	}
	header := new(mail.Header)
	header.SetAddressList("to", []*mail.Address{{Address: "bob@x.example"}})
	header.SetSubject("Offer")
	c, err = app.NewComposer(acct, conf, acct.Worker(), false, "", header, nil,
		strings.NewReader("text\n"))
	if err != nil {
		t.Fatal(err)
	}
	app.NewTab(c, "Offer")
	return c, sent, state
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); {
		select {
		case fn := <-ui.Callbacks:
			fn()
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s, notices %q", what, app.Notices())
		}
	}
}

func deliveries(sent string) int {
	data, _ := os.ReadFile(sent)
	return strings.Count(string(data), "one")
}

func noticed(text string) func() bool {
	old := len(app.Notices())
	return func() bool {
		return strings.Contains(strings.Join(app.Notices()[old:], "\n"), text)
	}
}

func answer(text string) {
	for _, r := range text {
		app.Drawable().Event(vaxis.Key{Keycode: r, Text: string(r)})
	}
	app.Drawable().Event(vaxis.Key{Keycode: vaxis.KeyEnter})
}

func TestStoppedSenderMeansAskBeforeSendingAgain(t *testing.T) {
	c, sent, _ := openMail(t, "kill -9 $$")
	told, lied := noticed("may have been sent"), noticed("nothing is lost")
	if err := (Send{}).Execute([]string{"send"}); err != nil {
		t.Fatal(err)
	}
	until(t, "the result", told)
	if lied() {
		t.Fatal("claims that nothing was sent")
	}
	if !c.MaybeSent() {
		t.Fatal("y would send it again without a question")
	}
	if err := (Send{}).Execute([]string{"send"}); err != nil {
		t.Fatal(err)
	}
	answer("n")
	time.Sleep(50 * time.Millisecond)
	if n := deliveries(sent); n != 1 {
		t.Fatalf("sent %d times", n)
	}
}

func TestAsksBeforeSendingWhatCannotBeRecorded(t *testing.T) {
	_, sent, state := openMail(t, "exit 0")
	dirs, _ := filepath.Glob(filepath.Join(state, "aerc", "drafts", "*"))
	if len(dirs) != 1 {
		t.Fatalf("drafts: %q", dirs)
	}
	if err := os.Chmod(dirs[0], 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dirs[0], 0o700) })
	for _, test := range []struct {
		answer string
		want   int
	}{{"n", 0}, {"y", 1}} {
		told := noticed("may come back")
		if err := (Send{}).Execute([]string{"send"}); err != nil {
			t.Fatal(err)
		}
		until(t, "the question", told)
		if n := deliveries(sent); n != 0 {
			t.Fatal("sent before the answer")
		}
		answer(test.answer)
		if test.want > 0 {
			until(t, "delivery", func() bool { return deliveries(sent) > 0 })
		}
		time.Sleep(50 * time.Millisecond)
		if n := deliveries(sent); n != test.want {
			t.Fatalf("answer %q: sent %d times", test.answer, n)
		}
	}
}
