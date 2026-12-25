package msg

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message/mail"

	"git.sr.ht/~rjarry/aerc/app"
	"git.sr.ht/~rjarry/aerc/commands/account"
	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/spool"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

type idleBackend struct{}

func (idleBackend) Run()                               {}
func (idleBackend) Capabilities() *models.Capabilities { return &models.Capabilities{} }
func (idleBackend) PathSeparator() string              { return "/" }

type actRig struct {
	*testing.T
	dir    string
	store  *lib.MessageStore
	worker *types.Worker
	queue  actionQueue
	old    int
}

// newActRig has a gate: commands start with `. gate`, and wait until open().
func newActRig(t *testing.T) *actRig {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	config.Ui.StyleSetName, config.Ui.StyleSetDirs = "default", []string{"../../stylesets"}
	if err := config.Ui.LoadStyle(); err != nil {
		t.Fatal(err)
	}
	app.Init(nil, nil, nil, nil, nil)
	worker := types.NewWorker("test")
	worker.Backend = idleBackend{}
	store := lib.NewMessageStore(worker, "inbox",
		func() *config.UIConfig { return &config.UIConfig{} },
		nil, nil, nil, nil, nil, nil, nil)
	store.Configure(nil)
	store.Update(&types.DirectoryContents{Uids: []models.UID{"a", "b", "c"}})
	return &actRig{T: t, dir: t.TempDir(), store: store, worker: worker, old: len(app.Notices())}
}

func (r *actRig) do(uid models.UID, command string) *action {
	r.Helper()
	a := &action{
		label: "Archive", what: string(uid), store: r.store, acct: &app.AccountView{},
		uids: []models.UID{uid}, input: []byte("Message-ID: <" + uid + ">\n\n"),
		undo: "echo undo >>" + r.log(), listed: r.store.Listed(),
	}
	a.command = fmt.Sprintf("while ! test -e %s/open; do sleep .01; done; %s", r.dir, command)
	if err := r.queue.add(a); err != nil {
		r.Fatal(err)
	}
	r.store.Withhold(a.uids)
	return a
}

func (r *actRig) log() string { return filepath.Join(r.dir, "log") }

// notice returns what was pushed since the rig was made.
func (r *actRig) notice() string {
	return strings.Join(app.Notices()[r.old:], "\n")
}

func (r *actRig) logged() string {
	b, _ := os.ReadFile(r.log())
	return strings.Join(strings.Fields(string(b)), " ")
}

// finish opens the gate and plays the UI thread until the queue is empty.
func (r *actRig) finish() {
	r.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, "open"), nil, 0o600); err != nil {
		r.Fatal(err)
	}
	for len(r.queue.pending) > 0 {
		select {
		case fn := <-ui.Callbacks:
			fn()
		case <-time.After(10 * time.Second):
			r.Fatal("action never finished")
		}
	}
}

func (r *actRig) wantRows(want ...models.UID) {
	r.Helper()
	if got := r.store.Uids(); !slices.Equal(got, want) {
		r.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestUndoRunsAfterTheActionItReverts(t *testing.T) {
	r := newActRig(t)
	r.do("a", "echo act >>"+r.log())
	r.wantRows("b", "c") // gone before the command got its lock
	if err := r.queue.revert(); err != nil {
		t.Fatal(err)
	}
	r.finish()
	if got := r.logged(); got != "act undo" {
		t.Fatalf("ran %q, want the action, then its undo", got)
	}
}

func TestUndoOfQueuedActionNeverRunsIt(t *testing.T) {
	r := newActRig(t)
	r.do("a", "echo a >>"+r.log())
	r.do("b", "echo b >>"+r.log())
	if err := r.queue.revert(); err != nil {
		t.Fatal(err)
	}
	r.wantRows("b", "c")
	r.finish()
	if got := r.logged(); got != "a" {
		t.Fatalf("ran %q, want only the first action", got)
	}
}

func TestFailedActionReturnsItsRowsAndCannotBeUndone(t *testing.T) {
	r := newActRig(t)
	r.do("a", "exit 65")
	r.finish()
	r.wantRows("a", "b", "c")
	if err := r.queue.revert(); err == nil {
		t.Fatal("offered to undo an action that never happened")
	}
}

func TestUndoOfFailedActionIsSkipped(t *testing.T) {
	r := newActRig(t)
	r.do("a", "exit 75")
	if err := r.queue.revert(); err != nil {
		t.Fatal(err)
	}
	r.finish()
	r.wantRows("a", "b", "c")
	if got := r.logged(); got != "" {
		t.Fatalf("ran %q after the action itself failed", got)
	}
}

// A killed aerc leaves a queued action behind; the next one must find it.
func TestQueuedActionSurvivesAsUnfinishedWork(t *testing.T) {
	r := newActRig(t)
	r.do("a", "true")
	queued := r.do("b", "true")
	queued.entry.Release() // what the kernel does when aerc is killed
	found := spool.Orphans(actionKind)
	// The first action may be starting its process right now. Between fork and
	// exec that process shares every lock.
	for i := 0; i < 200 && len(found) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		found = spool.Orphans(actionKind)
	}
	if len(found) != 1 || found[0].ID() != queued.entry.ID() {
		t.Fatalf("found %d unfinished actions, want the queued one", len(found))
	}
	info, _ := found[0].Read("info.json")
	if !strings.Contains(string(info), "Archive") {
		t.Fatalf("unfinished action does not say what it was: %s", info)
	}
	if _, err := found[0].Read("exit"); err == nil {
		t.Fatal("an action that never ran has an exit status")
	}
	r.queue.pending = r.queue.pending[:1]
	r.finish()
}

func headers(uid models.UID) *models.MessageInfo {
	h := new(mail.Header)
	h.SetMessageID(string(uid))
	return &models.MessageInfo{Uid: uid, RFC822Headers: h, Envelope: &models.Envelope{}}
}

// load answers header requests, as the backend does after a while, until the
// first action has what it needs.
func (r *actRig) load(uids ...models.UID) {
	r.Helper()
	for r.queue.pending[0].fetching > 0 {
		select {
		case msg := <-r.worker.Actions():
			if _, ok := msg.(*types.FetchMessageHeaders); !ok {
				continue
			}
			for _, uid := range uids {
				r.worker.ProcessMessage(&types.MessageInfo{
					Message: types.RespondTo(msg), Info: headers(uid),
				})
			}
			r.worker.ProcessMessage(&types.Done{Message: types.RespondTo(msg)})
		case <-time.After(5 * time.Second):
			r.Fatal("the headers were not requested")
		}
	}
}

// Rows of folded conversations have no headers until they are scrolled to.
func TestActionWaitsForHeadersThatAreNotLoaded(t *testing.T) {
	r := newActRig(t)
	first := &action{
		label: "Archive", store: r.store, acct: &app.AccountView{},
		command: "cat >>" + r.log(),
	}
	first.collect([]models.UID{"a"}, nil)
	if err := r.queue.add(first); err != nil {
		t.Fatalf("the key press was lost: %v", err)
	}
	r.do("b", "cat >>"+r.log())
	r.load("a")
	r.finish()
	if got := r.logged(); got != "Message-Id: <a> Message-ID: <b>" {
		t.Fatalf("ran with %q, want a, then b", got)
	}
}

func TestActionOnMailThatIsGoneIsReported(t *testing.T) {
	r := newActRig(t)
	a := &action{
		label: "Archive", store: r.store, acct: &app.AccountView{},
		command: "echo ran >>" + r.log(),
	}
	a.collect([]models.UID{"a"}, nil)
	if err := r.queue.add(a); err != nil {
		t.Fatal(err)
	}
	r.load()
	r.finish()
	if r.logged() != "" || !strings.Contains(r.notice(), "NOT saved") {
		t.Fatalf("ran %q, notice %q", r.logged(), r.notice())
	}
}

// The command decides about late replies with this list.
func TestActionTellsWhichMessagesWereListed(t *testing.T) {
	r := newActRig(t)
	r.do("a", "cp $AERC_ACTION_DIR/seen "+r.log()+"; echo kept one >$AERC_ACTION_DIR/notice")
	r.finish()
	if got := r.logged(); got != "a" {
		t.Fatalf("seen = %q", got)
	}
	if got := r.notice(); !strings.Contains(got, "kept one") {
		t.Fatalf("notice = %q, want what the command said", got)
	}
}

func TestUndoThatCannotStartIsNoticed(t *testing.T) {
	r := newActRig(t)
	r.do("a", "true")
	r.finish()
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", blocked)
	if err := r.queue.revert(); err != nil {
		t.Fatal(err)
	}
	if got := r.notice(); !strings.Contains(got, "not started") {
		t.Fatalf("notice = %q", got)
	}
	if len(r.queue.undoable) != 1 {
		t.Fatal("the undo cannot be tried again")
	}
}

func TestRestartReportsAnActionThatFailsLater(t *testing.T) {
	r := newActRig(t)
	a := r.do("a", "echo no such mail; exit 65")
	for i := 0; a.entry.Status() == spool.NotStarted && i < 500; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	a.entry.Release() // aerc is killed
	ReportLostActions()
	if got := r.notice(); got != "" {
		t.Fatalf("notice %q while it still runs", got)
	}
	if err := os.WriteFile(filepath.Join(r.dir, "open"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for !strings.Contains(r.notice(), "no such mail") {
		select {
		case fn := <-ui.Callbacks:
			r.queue.pending = []*action{a} // the dead aerc shares this process
			fn()
		case <-time.After(10 * time.Second):
			t.Fatal("the failure was never reported")
		}
	}
}

// The first command changes every message of a conversation. The second one must
// not take those that the list does not show for new mail.
func TestLaterActionsKnowWhatEarlierOnesFound(t *testing.T) {
	r := newActRig(t)
	r.do("a", "printf 'old1\\nold2' >$AERC_ACTION_DIR/known")
	r.do("a", "cp $AERC_ACTION_DIR/seen "+r.log())
	r.finish()
	if got := r.logged(); got != "a old1 old2" {
		t.Fatalf("seen = %q", got)
	}
}

func TestActionWithUnknownResultIsNotCalledFailed(t *testing.T) {
	r := newActRig(t)
	r.do("a", "echo no space left; exit 128")
	r.finish()
	if got := r.notice(); strings.Contains(got, "NOT saved") || !strings.Contains(got, "nobody knows") {
		t.Fatalf("notice = %q", got)
	}
	if err := r.queue.revert(); err != nil {
		t.Fatalf("it may have been done, but cannot be undone: %v", err)
	}
	r.finish()
	if got := r.logged(); got != "undo" {
		t.Fatalf("ran %q", got)
	}
}

func TestUndoAfterARestartSaysWhyThereIsNothing(t *testing.T) {
	r := newActRig(t)
	if err := r.queue.revert(); err == nil || !strings.Contains(err.Error(), "until aerc closes") {
		t.Fatalf("err = %v", err)
	}
	r.do("a", "true")
	r.finish()
	for range 2 {
		err := r.queue.revert()
		r.finish()
		if err != nil && strings.Contains(err.Error(), "until aerc closes") {
			t.Fatalf("err = %v, but nothing was lost", err)
		}
	}
}

func TestActionInTheViewerKnowsOnlyWhatWasListed(t *testing.T) {
	a := newSafetyApp(t, "work")
	acct := a.account("work")
	log := filepath.Join(a.dir, "seen")
	b := a.backends["work"]
	// The second message answers the first, and so will the late one.
	b.Lock()
	b.mail[1] = safetyMessage("work-2", "second", "two\n", "In-Reply-To: <work-1@example.invalid>")
	b.Unlock()
	acct.Store().ResetList()
	acct.Store().SetThreadedView(true)
	acct.Store().Sort(nil, nil)
	conversation := func(n int) func() bool {
		return func() bool { return len(acct.Store().Conversation("work-1")) == n }
	}
	fetch := func(uids ...models.UID) { acct.Store().FetchHeaders(uids, nil) }
	a.until("list", func() bool { return len(acct.Store().Uids()) == 3 })
	fetch("work-1", "work-2", "work-3")
	a.until("conversation", conversation(2))
	open := func(uid models.UID) *app.MessageViewer {
		acct.Store().Select(uid)
		if err := (account.ViewMessage{}).Execute([]string{"view-message"}); err != nil {
			t.Fatal(err)
		}
		a.until("viewer", func() bool {
			_, ok := app.SelectedTabContent().(*app.MessageViewer)
			return ok
		})
		return app.SelectedTabContent().(*app.MessageViewer)
	}
	seen := func() []string {
		_ = os.Remove(log)
		err := Act{Keep: true, Command: "cp $AERC_ACTION_DIR/seen " + log}.Execute([]string{"act"})
		if err != nil {
			t.Fatal(err)
		}
		a.until("action", func() bool { return len(queue.pending) == 0 })
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(string(data))
	}
	mv := open("work-1")
	a.settle()
	b.Lock()
	b.mail = append(b.mail, safetyMessage("late", "zed", "late\n",
		"In-Reply-To: <work-1@example.invalid>"))
	b.Unlock()
	acct.Store().Sort(nil, nil)
	a.until("late mail", func() bool { return len(acct.Store().Uids()) == 4 })
	fetch("late")
	a.until("late mail in the conversation", conversation(3))
	if got := seen(); slices.Contains(got, "late") || !slices.Contains(got, "work-2") {
		t.Fatalf("seen = %q, but nothing told about the late mail", got)
	}
	app.RemoveTab(mv, true)
	acct.Store().Drawn()
	if got := seen(); !slices.Contains(got, "late") {
		t.Fatalf("seen = %q after the list was on screen again", got)
	}
}

func TestRecallGoesToTheTabThatIsOpen(t *testing.T) {
	a := newSafetyApp(t, "work")
	recall := func() {
		app.SelectTab("work")
		if err := (Recall{Force: true, SkipEditor: true}).Execute([]string{"recall"}); err != nil {
			t.Fatal(err)
		}
	}
	composers := func() (n int) {
		for i := 0; app.GetTab(i) != nil; i++ {
			if _, ok := app.GetTab(i).Content.(*app.Composer); ok {
				n++
			}
		}
		return n
	}
	recall()
	recall() // before the first one is there
	first := a.waitComposer()
	a.settle()
	recall()
	a.settle()
	if n := composers(); n != 1 {
		t.Fatalf("%d tabs with the same draft", n)
	}
	if app.SelectedTabContent() != ui.Drawable(first) {
		t.Fatal("the open tab was not selected")
	}
	app.RemoveTab(first, true)
}
