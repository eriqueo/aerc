package msg

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.sr.ht/~rjarry/aerc/app"
	"git.sr.ht/~rjarry/aerc/commands/account"
	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib/log"
	"git.sr.ht/~rjarry/aerc/lib/rfc822"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/handlers"
	"git.sr.ht/~rjarry/aerc/worker/types"
	"git.sr.ht/~rockorager/vaxis"
	"github.com/emersion/go-message/mail"
)

// These tests run the real commands, account views, message stores, dialogs
// and composers. Only the mail backend is replaced: it holds synthetic
// messages in memory and records every action it is asked to perform.

type safetyBackend struct {
	worker    *types.Worker
	separator string
	mail      []*safetyMail
	resolved  *safetyMail // answer to ResolveThreadMessage
	moveErr   error
	hold      atomic.Bool // withhold MoveMessages answers until released
	release   chan struct{}
	quit      chan struct{}

	sync.Mutex
	actions []types.WorkerMessage
}

type safetyMail struct {
	info *models.MessageInfo
	body string
}

func (b *safetyBackend) Capabilities() *models.Capabilities { return &models.Capabilities{} }
func (b *safetyBackend) PathSeparator() string              { return b.separator }

func (b *safetyBackend) find(uid models.UID) *safetyMail {
	for _, m := range append([]*safetyMail{b.resolved}, b.mail...) {
		if m != nil && m.info.Uid == uid {
			return m
		}
	}
	return nil
}

func (b *safetyBackend) Run() {
	for {
		var action types.WorkerMessage
		select {
		case <-b.quit:
			return
		case action = <-b.worker.Actions():
		}
		b.Lock()
		b.actions = append(b.actions, action)
		b.Unlock()
		reply := types.RespondTo(action)
		post := func(m types.WorkerMessage) { b.worker.PostMessage(m, nil) }
		switch action := action.(type) {
		case *types.ListDirectories:
			post(&types.Directory{Message: reply, Dir: &models.Directory{Name: "Inbox"}})
		case *types.FetchDirectoryContents:
			var uids []models.UID
			for _, m := range b.mail {
				uids = append(uids, m.info.Uid)
			}
			post(&types.DirectoryContents{Message: reply, Uids: uids})
		case *types.FetchMessageHeaders:
			for _, uid := range action.Uids {
				post(&types.MessageInfo{Message: reply, Info: b.find(uid).info})
			}
		case *types.FetchMessageBodyPart:
			m := b.find(action.Uid)
			post(&types.MessageBodyPart{Message: reply, Part: &models.MessageBodyPart{
				Uid: action.Uid, Reader: strings.NewReader(m.body),
			}})
		case *types.ResolveThreadMessage:
			if b.resolved == nil {
				post(&types.Error{Message: reply, Error: errors.New("no visible message")})
			} else {
				post(&types.ResolvedThreadMessage{Message: reply, Info: b.resolved.info})
			}
		case *types.MoveMessages:
			if b.hold.Load() {
				select {
				case <-b.release:
				case <-b.quit:
					return
				}
			}
			if b.moveErr != nil {
				post(&types.Error{Message: reply, Error: b.moveErr})
				continue
			}
			post(&types.MessagesDeleted{Message: reply, Uids: action.Uids})
		}
		post(&types.Done{Message: reply})
	}
}

// recorded returns all actions of one type, in the order they were received.
func recorded[T types.WorkerMessage](b *safetyBackend) []T {
	b.Lock()
	defer b.Unlock()
	var out []T
	for _, a := range b.actions {
		if a, ok := a.(T); ok {
			out = append(out, a)
		}
	}
	return out
}

type safetyRaw struct {
	uid models.UID
	raw string
}

func (m safetyRaw) NewReader() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(m.raw)), nil
}
func (m safetyRaw) ModelFlags() (models.Flags, error) { return 0, nil }
func (m safetyRaw) Labels() ([]string, error)         { return nil, nil }
func (m safetyRaw) UID() models.UID                   { return m.uid }

func safetyMessage(uid, from, body string, headers ...string) *safetyMail {
	raw := "From: " + from + " <" + from + "@example.invalid>\r\n" +
		"To: me@example.invalid\r\nSubject: Subject " + uid + "\r\n" +
		"Date: Tue, 10 Nov 2026 10:00:00 +0000\r\n" +
		"Message-ID: <" + uid + "@example.invalid>\r\n"
	for _, h := range headers {
		raw += h + "\r\n"
	}
	info, err := rfc822.MessageInfo(safetyRaw{models.UID(uid), raw + "\r\n" + body})
	if err != nil {
		panic(err)
	}
	return &safetyMail{info: info, body: body}
}

type safetyApp struct {
	t        *testing.T
	backends map[string]*safetyBackend
	dir      string
	log      string
}

// newSafetyApp starts aerc's UI with one account per name. Accounts called
// "notmuch*" are notmuch accounts, any other is not. The first tab is selected.
func newSafetyApp(t *testing.T, names ...string) *safetyApp {
	t.Helper()
	a := &safetyApp{t: t, backends: map[string]*safetyBackend{}, dir: t.TempDir()}
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, text string, mode os.FileMode) string {
		path := filepath.Join(a.dir, name)
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("TMPDIR", a.dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(a.dir, "state")) // drafts
	// Links are recorded here instead of being opened in a browser.
	opener := write("opener",
		"#!/bin/sh\nprintf '%s\\n' \"$1\" >> \"${0%/*}/opened\"\n", 0o700)
	conf := write("aerc.conf", fmt.Sprintf(`[general]
pgp-provider=internal
log-level=error
[ui]
stylesets-dirs=%s/stylesets
dirlist-delay=0s
[compose]
editor=true
reply-to-self=false
[templates]
template-dirs=%s/templates
[openers]
x-scheme-handler/*=sh %s {}
`, repo, repo, opener), 0o600)
	accounts := ""
	for _, name := range names {
		accounts += fmt.Sprintf("[%s]\nsource=safety://%s\nfrom=Me <me@example.invalid>\n"+
			"default=Inbox\narchive=Archive\noutgoing=/bin/false\ntrusted-authres=*\n", name, name)
	}
	acctConf := write("accounts.conf", accounts, 0o600)
	binds := write("binds.conf", "", 0o600)
	oldAccounts, oldOpeners := config.Accounts, config.Openers
	config.Accounts, config.Openers = nil, nil
	if err := config.LoadConfigFromFile(&a.dir, nil, conf, binds, acctConf); err != nil {
		t.Fatal(err)
	}
	a.log = filepath.Join(a.dir, "log")
	logfile, err := os.Create(a.log)
	if err != nil {
		t.Fatal(err)
	}
	_ = log.Init(logfile, false, log.DEBUG)

	quit := make(chan struct{})
	handlers.RegisterWorkerFactory("safety", func(w *types.Worker) (types.Backend, error) {
		b := &safetyBackend{
			worker: w, separator: "/", quit: quit, release: make(chan struct{}),
			mail: []*safetyMail{
				safetyMessage(w.Name()+"-1", "first", "one\n"),
				safetyMessage(w.Name()+"-2", "second", "two\n"),
				safetyMessage(w.Name()+"-3", "third", "three\n"),
			},
		}
		a.backends[w.Name()] = b
		return b, nil
	})
	for _, acct := range config.Accounts {
		acct.Backend = "imap"
		if strings.HasPrefix(acct.Name, "notmuch") {
			acct.Backend = "notmuch"
		}
	}
	app.Init(nil, nil, nil, nil, nil)
	t.Cleanup(func() {
		app.CloseDialog()
		close(quit)
		for a.step(20 * time.Millisecond) {
		}
		// The log's lock orders this after the last line any command logged.
		log.Debugf("test done")
		config.Accounts, config.Openers = oldAccounts, oldOpeners
		_ = log.Init(nil, false, log.DEBUG)
	})
	for _, name := range names {
		acct := a.account(name)
		a.until("folder of "+name, func() bool {
			_, err := acct.SelectedMessage()
			return err == nil && len(acct.Store().Uids()) == 3
		})
	}
	app.SelectTab(names[0])
	return a
}

func (a *safetyApp) account(name string) *app.AccountView {
	a.t.Helper()
	acct, err := app.Account(name)
	if err != nil {
		a.t.Fatal(err)
	}
	return acct
}

// step runs one iteration of aerc's main loop.
func (a *safetyApp) step(wait time.Duration) bool {
	select {
	case msg := <-types.WorkerMessages:
		app.HandleMessage(msg)
	case callback := <-ui.Callbacks:
		callback()
	case <-ui.Redraw:
	case <-time.After(wait):
		return false
	}
	return true
}

func (a *safetyApp) until(what string, ok func() bool) {
	a.t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); a.step(5 * time.Millisecond) {
		if time.Now().After(end) {
			a.t.Fatalf("timed out waiting for %s\n%s", what, a.logged())
		}
	}
}

// settle proves absence: every backend has answered everything queued so far,
// and the main loop has handled those answers.
func (a *safetyApp) settle() {
	a.t.Helper()
	for range 2 {
		for name, b := range a.backends {
			done := false
			b.worker.PostAction(&types.CheckMail{}, func(m types.WorkerMessage) {
				_, isDone := m.(*types.Done)
				done = done || isDone
			})
			a.until("backend "+name, func() bool { return done })
		}
	}
}

func (a *safetyApp) keys(keys ...rune) {
	for _, k := range keys {
		app.Drawable().Event(vaxis.Key{Keycode: k})
	}
}

func (a *safetyApp) logged() string {
	data, err := os.ReadFile(a.log)
	if err != nil {
		a.t.Fatal(err)
	}
	return string(data)
}

func (a *safetyApp) opened() string {
	data, _ := os.ReadFile(filepath.Join(a.dir, "opened"))
	return string(data)
}

func (a *safetyApp) openerExited() bool { return strings.Contains(a.logged(), "exited. err=") }

func (a *safetyApp) composer() *app.Composer {
	c, _ := app.SelectedTabContent().(*app.Composer)
	return c
}

func (a *safetyApp) waitComposer() *app.Composer {
	a.t.Helper()
	a.until("composer", func() bool { return a.composer() != nil })
	return a.composer()
}

func (a *safetyApp) noMailChanged(name string) {
	a.t.Helper()
	a.settle()
	b := a.backends[name]
	if n := len(recorded[*types.MoveMessages](b)) + len(recorded[*types.DeleteMessages](b)) +
		len(recorded[*types.AnsweredMessages](b)) + len(recorded[*types.ForwardedMessages](b)) +
		len(recorded[*types.AppendMessage](b)); n != 0 {
		a.t.Fatalf("%d unexpected mail changes in account %s", n, name)
	}
}

func safetyHeader(t *testing.T, c *app.Composer) *mail.Header {
	t.Helper()
	h, err := c.PrepareHeader()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func onlyMove(t *testing.T, b *safetyBackend) *types.MoveMessages {
	t.Helper()
	moves := recorded[*types.MoveMessages](b)
	if len(moves) != 1 {
		t.Fatalf("%d moves, want 1", len(moves))
	}
	return moves[0]
}

func TestComposeThreadReplyArchivesOnlyTheResolvedMessage(t *testing.T) {
	// The other account is selected: its thread IDs mean something else.
	a := newSafetyApp(t, "other", "notmuch")
	nm := a.backends["notmuch"]
	nm.resolved = safetyMessage("resolved", "correspondent", "hello\n")

	if err := (composeThread{Action: "reply", Thread: "1f"}).Execute(nil); err != nil {
		t.Fatal(err)
	}
	c := a.waitComposer()
	if got := recorded[*types.ResolveThreadMessage](nm); len(got) != 1 || got[0].ThreadID != "1f" {
		t.Fatalf("resolve requests = %+v", got)
	}
	if got := recorded[*types.ResolveThreadMessage](a.backends["other"]); len(got) != 0 {
		t.Fatal("thread ID was sent to another account's database")
	}
	if c.Account().Name() != "notmuch" {
		t.Fatalf("reply is sent from account %q", c.Account().Name())
	}
	h := safetyHeader(t, c)
	to, _ := h.AddressList("to")
	ref, _ := h.MsgIDList("in-reply-to")
	if len(to) != 1 || to[0].Address != "correspondent@example.invalid" ||
		!slices.Equal(ref, []string{"resolved@example.invalid"}) {
		t.Fatalf("reply goes to %v in reply to %v", to, ref)
	}

	c.SetSent(ARCHIVE_FLAT)
	app.RemoveTab(c, true)
	a.settle()
	move := onlyMove(t, nm)
	if !slices.Equal(move.Uids, []models.UID{"resolved"}) || move.Destination != "Archive" {
		t.Fatalf("moved %v to %q", move.Uids, move.Destination)
	}
	// A thread does not say which copy to move, so several must be refused.
	if move.MultiFileStrategy == nil || *move.MultiFileStrategy != types.Refuse {
		t.Fatalf("multi-file strategy = %v, want refuse", move.MultiFileStrategy)
	}
	answered := recorded[*types.AnsweredMessages](nm)
	if len(answered) != 1 || !slices.Equal(answered[0].Uids, []models.UID{"resolved"}) {
		t.Fatalf("answered = %+v", answered)
	}
	a.noMailChanged("other")
}

func TestComposeThreadForwardMarksOnlyTheResolvedMessage(t *testing.T) {
	a := newSafetyApp(t, "other", "notmuch")
	nm := a.backends["notmuch"]
	nm.resolved = safetyMessage("resolved", "correspondent", "hello forward\n")
	if err := (composeThread{Action: "forward", Thread: "1f"}).Execute(nil); err != nil {
		t.Fatal(err)
	}
	c := a.waitComposer()
	if subject, _ := safetyHeader(t, c).Subject(); subject != "Fwd: Subject resolved" {
		t.Fatalf("subject = %q", subject)
	}
	if body, err := c.GetBody(); err != nil || !strings.Contains(body.String(), "hello forward") {
		t.Fatalf("body = %v, %v", body, err)
	}
	c.SetSent("")
	app.RemoveTab(c, true)
	a.settle()
	got := recorded[*types.ForwardedMessages](nm)
	if len(got) != 1 || !slices.Equal(got[0].Uids, []models.UID{"resolved"}) {
		t.Fatalf("forwarded = %+v", got)
	}
	a.noMailChanged("other")
}

func TestComposeThreadRefusesAmbiguousRequests(t *testing.T) {
	const good = "1f"
	tests := []struct {
		name, action, thread string
		accounts             []string
	}{
		{"unknown action", "delete", good, []string{"notmuch"}},
		{"empty thread", "reply", "", []string{"notmuch"}},
		{"query injection", "reply", "1f or tag:inbox", []string{"notmuch"}},
		{"prefixed thread", "forward", "thread:1f", []string{"notmuch"}},
		{"too long", "reply", strings.Repeat("a", 65), []string{"notmuch"}},
		{"no notmuch account", "reply", good, []string{"other"}},
		{"two notmuch accounts", "reply", good, []string{"notmuch", "notmuch-too"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a := newSafetyApp(t, test.accounts...)
			if err := (composeThread{Action: test.action, Thread: test.thread}).Execute(nil); err == nil {
				t.Fatal("request was accepted")
			}
			a.settle()
			for name, b := range a.backends {
				if n := len(recorded[*types.ResolveThreadMessage](b)); n != 0 {
					t.Fatalf("%d resolve requests sent to %s", n, name)
				}
			}
		})
	}
}

func TestForwardNeverCutsALongLine(t *testing.T) {
	a := newSafetyApp(t, "notmuch")
	// Longer than bufio.Scanner accepts in one line.
	a.backends["notmuch"].resolved = safetyMessage("resolved", "x",
		"start\n"+strings.Repeat("a", 70*1024)+"\nend\n")
	if err := (composeThread{Action: "forward", Thread: "1f"}).Execute(nil); err != nil {
		t.Fatal(err)
	}
	body, err := a.waitComposer().GetBody()
	if err != nil {
		t.Fatal(err)
	}
	if text := body.String(); !strings.Contains(text, strings.Repeat("a", 70*1024)) ||
		!strings.Contains(text, "\nend") {
		t.Fatalf("forward quotes only %d bytes of the message", len(text))
	}
}

func TestReplyArchivesInItsOwnAccountAfterTabSwitch(t *testing.T) {
	for archiveType, want := range map[string]string{
		ARCHIVE_FLAT:  "Archive",
		ARCHIVE_YEAR:  "Archive/2026",
		ARCHIVE_MONTH: "Archive/2026/11",
	} {
		t.Run(archiveType, func(t *testing.T) {
			a := newSafetyApp(t, "first", "second")
			a.backends["second"].separator = "."
			a.account("first").Store().Select("first-2")
			if err := (reply{}).Execute([]string{"reply"}); err != nil {
				t.Fatal(err)
			}
			c := a.waitComposer()
			app.SelectTab("second")
			c.SetSent(archiveType)
			app.RemoveTab(c, true)
			a.settle()
			move := onlyMove(t, a.backends["first"])
			if !slices.Equal(move.Uids, []models.UID{"first-2"}) || move.Destination != want {
				t.Fatalf("moved %v to %q, want first-2 to %q", move.Uids, move.Destination, want)
			}
			// An ordinary reply leaves the configured strategy in charge.
			if move.MultiFileStrategy != nil {
				t.Fatalf("multi-file strategy = %v, want account default", *move.MultiFileStrategy)
			}
			a.noMailChanged("second")
		})
	}
}

func TestReplyWithoutArchiveMovesNothing(t *testing.T) {
	a := newSafetyApp(t, "first")
	b := a.backends["first"]
	for wantAnswered, sent := range []bool{false, true} {
		if err := (reply{}).Execute([]string{"reply"}); err != nil {
			t.Fatal(err)
		}
		c := a.waitComposer()
		if sent {
			c.SetSent("")
		}
		app.RemoveTab(c, true)
		a.settle()
		moves, answered := len(recorded[*types.MoveMessages](b)), len(recorded[*types.AnsweredMessages](b))
		if moves != 0 || answered != wantAnswered {
			t.Fatalf("sent=%v: moves=%d answered=%d", sent, moves, answered)
		}
	}
}

func TestArchiveMovesExactlyTheMarkedMessages(t *testing.T) {
	a := newSafetyApp(t, "first")
	store := a.account("first").Store()
	store.Select("first-1")
	store.Marker().Mark("first-2")
	store.Marker().Mark("first-3")
	if err := (Archive{Type: ARCHIVE_FLAT}).Execute(nil); err != nil {
		t.Fatal(err)
	}
	a.settle()
	uids := slices.Clone(onlyMove(t, a.backends["first"]).Uids)
	slices.Sort(uids)
	if !slices.Equal(uids, []models.UID{"first-2", "first-3"}) {
		t.Fatalf("moved %v, want the two marked messages", uids)
	}
	if !slices.Equal(store.Uids(), []models.UID{"first-1"}) {
		t.Fatalf("left in folder: %v", store.Uids())
	}
}

func TestFailedArchiveIsNotReportedAsDone(t *testing.T) {
	a := newSafetyApp(t, "first")
	a.backends["first"].moveErr = errors.New("disk full")
	if err := (Archive{Type: ARCHIVE_FLAT}).Execute(nil); err != nil {
		t.Fatal(err)
	}
	a.settle()
	logs := a.logged()
	if !strings.Contains(logs, "disk full") || strings.Contains(logs, "archived to") {
		t.Fatalf("failed archive was reported wrongly:\n%s", logs)
	}
	if n := len(a.account("first").Store().Deleted); n != 0 {
		t.Fatalf("%d messages still hidden after a failed move", n)
	}
}

// A slow archive finishing in one account must not close or advance the
// message being read in another.
func TestLateArchiveLeavesTheVisibleMessageAlone(t *testing.T) {
	for _, sameAccount := range []bool{false, true} {
		t.Run(fmt.Sprintf("same account %v", sameAccount), func(t *testing.T) {
			a := newSafetyApp(t, "first", "second")
			b := a.backends["first"]
			b.hold.Store(true)
			if err := (Archive{Type: ARCHIVE_FLAT}).Execute(nil); err != nil {
				t.Fatal(err)
			}
			if !sameAccount {
				app.SelectTab("second")
			}
			if err := (account.ViewMessage{Peek: true}).Execute([]string{"view"}); err != nil {
				t.Fatal(err)
			}
			viewer, ok := app.SelectedTabContent().(*app.MessageViewer)
			if !ok {
				t.Fatal("message was not opened")
			}
			close(b.release)
			a.until("archive report", func() bool { return strings.Contains(a.logged(), "archived to") })
			a.settle()
			for a.step(20 * time.Millisecond) {
			}
			// Control: in the same account the viewer is closed.
			if kept := app.SelectedTabContent() == ui.Drawable(viewer); kept == sameAccount {
				t.Fatalf("viewer kept = %v", kept)
			}
		})
	}
}

const (
	authPass     = "Authentication-Results: mx.example.invalid; dkim=pass header.d=list.invalid"
	oneClickPost = "List-Unsubscribe-Post: List-Unsubscribe=One-Click"
)

// unsubscribeFrom runs :unsubscribe on a selected message with these headers.
func unsubscribeFrom(t *testing.T, headers ...string) (*safetyApp, error) {
	t.Helper()
	a := newSafetyApp(t, "first")
	store := a.account("first").Store()
	store.Messages["first-1"] = safetyMessage("first-1", "list", "body\n", headers...).info
	store.Select("first-1")
	return a, Unsubscribe{}.Execute([]string{"unsubscribe"})
}

func TestUnsubscribeRequiresPassingDKIM(t *testing.T) {
	const (
		link = "List-Unsubscribe: <mailto:leave@list.invalid>"
		fail = "Authentication-Results: mx.example.invalid; dkim=fail header.d=evil.invalid"
	)
	for name, headers := range map[string][]string{
		"missing": {link},
		"failing": {link, fail},
		"mixed":   {link, authPass, fail},
	} {
		t.Run(name, func(t *testing.T) {
			a, err := unsubscribeFrom(t, headers...)
			if err == nil {
				t.Fatal("unsubscribe accepted an unauthenticated link")
			}
			a.keys(vaxis.KeyEnter)
			a.settle()
			if a.composer() != nil {
				t.Fatal("unsubscribe mail was composed")
			}
		})
	}
}

func TestUnsubscribeEmailNeedsConfirmation(t *testing.T) {
	const link = "List-Unsubscribe: <mailto:leave@list.invalid?subject=stop>"
	for name, test := range map[string]struct {
		keys    []rune
		compose bool
	}{
		"nothing pressed": {nil, false},
		"escape":          {[]rune{vaxis.KeyEsc}, false},
		"cancel":          {[]rune{vaxis.KeyLeft, vaxis.KeyEnter}, false},
		"confirm":         {[]rune{vaxis.KeyEnter}, true},
	} {
		t.Run(name, func(t *testing.T) {
			a, err := unsubscribeFrom(t, link, authPass)
			if err != nil {
				t.Fatal(err)
			}
			a.keys(test.keys...)
			a.settle()
			c := a.composer()
			if (c != nil) != test.compose {
				t.Fatalf("composer opened = %v, want %v", c != nil, test.compose)
			}
			if c == nil {
				return
			}
			h := safetyHeader(t, c)
			to, _ := h.AddressList("to")
			subject, _ := h.Subject()
			if len(to) != 1 || to[0].Address != "leave@list.invalid" || subject != "stop" {
				t.Fatalf("draft to %v, subject %q", to, subject)
			}
			if c.Sent() {
				t.Fatal("unsubscribe mail was sent without review")
			}
		})
	}
}

func TestUnsubscribeOneClickPostsOnceAndOnlyWhenChosen(t *testing.T) {
	for name, test := range map[string]struct {
		keys   []rune
		status int
		posts  int32
		log    string
	}{
		"escape":            {[]rune{vaxis.KeyEsc}, 200, 0, ""},
		"cancel":            {[]rune{vaxis.KeyLeft, vaxis.KeyEnter}, 200, 0, ""},
		"unsubscribe now":   {[]rune{vaxis.KeyEnter}, 200, 1, "request accepted by"},
		"last success code": {[]rune{vaxis.KeyEnter}, 299, 1, "request accepted by"},
		"redirect":          {[]rune{vaxis.KeyEnter}, 302, 1, "request returned 302"},
		"first redirect":    {[]rune{vaxis.KeyEnter}, 300, 1, "request returned 300"},
		"server error":      {[]rune{vaxis.KeyEnter}, 500, 1, "request returned 500"},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				body, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || r.URL.Path != "/leave" || string(body) != oneClickArg {
					t.Errorf("request = %s %s %q", r.Method, r.URL.Path, body)
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(test.status)
			}))
			defer server.Close()
			// The command builds its own client, so trust the test
			// certificate through the default transport it uses.
			old := http.DefaultTransport
			http.DefaultTransport = server.Client().Transport
			defer func() { http.DefaultTransport = old }()

			a, err := unsubscribeFrom(t, "List-Unsubscribe: <"+server.URL+"/leave>", oneClickPost, authPass)
			if err != nil {
				t.Fatal(err)
			}
			a.settle()
			if requests.Load() != 0 {
				t.Fatal("request sent before confirmation")
			}
			a.keys(test.keys...)
			if test.log != "" {
				a.until("result message", func() bool {
					return strings.Contains(a.logged(), "Unsubscribe request ")
				})
				if !strings.Contains(a.logged(), test.log) {
					t.Fatalf("missing %q in:\n%s", test.log, a.logged())
				}
			}
			a.settle()
			if got := requests.Load(); got != test.posts {
				t.Fatalf("%d requests, want %d", got, test.posts)
			}
			if a.opened() != "" || a.composer() != nil {
				t.Fatal("unsubscribe used a second method")
			}
		})
	}
}

// Without RFC 8058 consent, or over plain http, aerc must never POST.
func TestUnsubscribeOnlyOpensWebsiteWithoutSecureOneClick(t *testing.T) {
	for name, test := range map[string]struct {
		start   func(*httptest.Server)
		headers []string
	}{
		"https without one-click": {(*httptest.Server).StartTLS, nil},
		"http with one-click":     {(*httptest.Server).Start, []string{oneClickPost}},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(
				func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
			test.start(server)
			defer server.Close()
			url := server.URL + "/leave"
			a, err := unsubscribeFrom(t, append(test.headers, "List-Unsubscribe: <"+url+">", authPass)...)
			if err != nil {
				t.Fatal(err)
			}
			if a.opened() != "" {
				t.Fatal("website opened before confirmation")
			}
			a.keys(vaxis.KeyEnter)
			a.until("website", a.openerExited)
			if a.opened() != url+"\n" || requests.Load() != 0 {
				t.Fatalf("opened %q, %d direct requests", a.opened(), requests.Load())
			}
		})
	}
}

func TestUnsubscribeRunsTheMethodThatWasChosen(t *testing.T) {
	const links = "List-Unsubscribe: <mailto:leave@list.invalid>, <https://a.invalid/1>, <https://b.invalid/2>"
	for name, test := range map[string]struct {
		keys []rune
		open string
		to   string
	}{
		"escape":       {[]rune{vaxis.KeyEsc}, "", ""},
		"first https":  {[]rune{vaxis.KeyEnter, vaxis.KeyEnter}, "https://a.invalid/1\n", ""},
		"second https": {[]rune{vaxis.KeyRight, vaxis.KeyEnter, vaxis.KeyEnter}, "https://b.invalid/2\n", ""},
		"email":        {[]rune{vaxis.KeyRight, vaxis.KeyRight, vaxis.KeyEnter}, "", "leave@list.invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			a, err := unsubscribeFrom(t, links, authPass)
			if err != nil {
				t.Fatal(err)
			}
			a.keys(test.keys...)
			if test.open != "" {
				a.until("website", a.openerExited)
			}
			a.settle()
			if a.opened() != test.open {
				t.Fatalf("opened %q, want %q", a.opened(), test.open)
			}
			c := a.composer()
			if (c != nil) != (test.to != "") {
				t.Fatalf("composer opened = %v", c != nil)
			}
			if c != nil {
				to, _ := safetyHeader(t, c).AddressList("to")
				if len(to) != 1 || to[0].Address != test.to {
					t.Fatalf("draft to %v", to)
				}
			}
		})
	}
}
