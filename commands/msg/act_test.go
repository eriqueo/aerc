package msg

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.sr.ht/~rjarry/aerc/app"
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
	dir   string
	store *lib.MessageStore
	queue actionQueue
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
	return &actRig{T: t, dir: t.TempDir(), store: store}
}

func (r *actRig) do(uid models.UID, command string) *action {
	r.Helper()
	a := &action{
		label: "Archive", what: string(uid), store: r.store, acct: &app.AccountView{},
		uids: []models.UID{uid}, input: []byte("Message-ID: <" + uid + ">\n\n"),
		undo: "echo undo >>" + r.log(),
	}
	a.command = fmt.Sprintf("while ! test -e %s/open; do sleep .01; done; %s", r.dir, command)
	if err := r.queue.add(a); err != nil {
		r.Fatal(err)
	}
	r.store.Withhold(a.uids)
	return a
}

func (r *actRig) log() string { return filepath.Join(r.dir, "log") }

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
