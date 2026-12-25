package msg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/emersion/go-message/textproto"

	"git.sr.ht/~rjarry/aerc/app"
	"git.sr.ht/~rjarry/aerc/commands"
	"git.sr.ht/~rjarry/aerc/commands/mode"
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/log"
	"git.sr.ht/~rjarry/aerc/lib/spool"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

// Act runs an external command that decides about whole conversations.
type Act struct {
	Label   string `opt:"-l" required:"false" desc:"Name of the action in messages."`
	Undo    string `opt:"-u" required:"false" desc:"Command that reverts the action."`
	Keep    bool   `opt:"-k" desc:"Keep the conversations in the list."`
	Close   bool   `opt:"-c" desc:"Close the message viewer."`
	Command string `opt:"..."`
}

func init() {
	commands.Register(Act{})
	commands.Register(Undo{})
}

func (Act) Description() string {
	return "Run a command on the selected conversations and hide them at once."
}

func (Act) Context() commands.CommandContext {
	return commands.MESSAGE_LIST | commands.MESSAGE_VIEWER
}

func (Act) Aliases() []string {
	return []string{"act"}
}

const actionKind = "actions"

type action struct {
	id      string // shared by an action and its undo
	label   string
	what    string
	command string
	undo    string
	input   []byte
	uids    []models.UID
	keep    bool
	store   *lib.MessageStore
	acct    *app.AccountView
	reverts *action
	entry   *spool.Entry
	started bool
}

// actionInfo describes a pending action to the next aerc, should this one die.
type actionInfo struct {
	Label, What string
}

// actionQueue runs actions one at a time, in the order they were given: an
// undo must never overtake the action it reverts. Only the UI thread touches it.
type actionQueue struct {
	pending  []*action
	undoable []*action
}

var queue actionQueue

func (a Act) Execute(args []string) error {
	h := newHelper()
	store, err := h.store()
	if err != nil {
		return err
	}
	acct, err := h.account()
	if err != nil {
		return err
	}
	uids, err := h.markedOrSelectedUids()
	if err != nil {
		return err
	}
	var infos []*models.MessageInfo
	mv, inViewer := h.msgProvider.(*app.MessageViewer)
	if inViewer {
		// A sync may have sorted the open message into another folder.
		info, err := mv.SelectedMessage()
		if err != nil {
			return err
		}
		infos = append(infos, info)
	} else if infos, err = commands.MsgInfoFromUids(store, uids, h.statusInfo); err != nil {
		return err
	}
	if a.Label == "" {
		a.Label, _, _ = strings.Cut(a.Command, " ")
	}
	act := &action{
		label: a.Label, command: a.Command, undo: a.Undo, keep: a.Keep,
		store: store, acct: acct,
	}
	if err := act.collect(infos); err != nil {
		return err
	}
	if err := queue.add(act); err != nil {
		return err
	}
	store.Marker().ClearVisualMark()
	if !act.keep {
		store.Withhold(act.uids)
	}
	if inViewer && a.Close {
		app.RemoveTab(mv, true)
	}
	return nil
}

// collect gathers one message per conversation. The headers identify it, so no
// body has to be read and any number of conversations fits.
func (a *action) collect(infos []*models.MessageInfo) error {
	seen := make(map[models.UID]bool)
	var chosen []*models.MessageInfo
	for _, info := range infos {
		if seen[info.Uid] {
			continue
		}
		if info.Error != nil {
			return info.Error
		}
		if info.RFC822Headers == nil || info.Envelope == nil {
			return errors.New("Message headers are still loading")
		}
		for _, uid := range a.store.Conversation(info.Uid) {
			seen[uid] = true
			a.uids = append(a.uids, uid)
		}
		chosen = append(chosen, info)
	}
	if len(chosen) == 0 {
		return errors.New("No message selected")
	}
	var buf bytes.Buffer
	for _, info := range chosen {
		if len(chosen) > 1 {
			buf.WriteString("From aerc Thu Jan  1 00:00:00 1970\n")
		}
		err := textproto.WriteHeader(&buf, info.RFC822Headers.Header.Header)
		if err != nil {
			return err
		}
	}
	a.input = buf.Bytes()
	if len(chosen) == 1 {
		size := "1 message"
		if len(a.uids) > 1 {
			size = fmt.Sprintf("%d messages", len(a.uids))
		}
		a.what = fmt.Sprintf("conversation, %s: %s", size, chosen[0].Envelope.Subject)
	} else {
		a.what = fmt.Sprintf("%d conversations, %d messages", len(chosen), len(a.uids))
	}
	return nil
}

func (q *actionQueue) add(a *action) error {
	entry, err := spool.Create(actionKind)
	if err != nil {
		return fmt.Errorf("%s not started: %w", a.label, err)
	}
	info, err := json.Marshal(actionInfo{a.label, a.what})
	if err == nil {
		err = entry.Write("info.json", info)
	}
	if err == nil {
		err = entry.Write("input", a.input)
	}
	if err != nil {
		_ = entry.Remove()
		return fmt.Errorf("%s not started: %w", a.label, err)
	}
	a.entry = entry
	if a.id == "" {
		a.id = entry.ID()
	}
	q.pending = append(q.pending, a)
	if a.undo != "" {
		q.undoable = append(q.undoable, a)
	}
	// A running action finishes on its own if aerc quits. One that still
	// waits for its turn would not.
	mode.NoQuit()
	app.PushStatus(fmt.Sprintf("%s: %s", a.label, a.what), 10*time.Second)
	q.next()
	return nil
}

func (q *actionQueue) next() {
	if len(q.pending) == 0 || q.pending[0].started {
		return
	}
	a := q.pending[0]
	a.started = true
	mode.NoQuitDone()
	go func() {
		defer log.PanicHandler()
		output, err := a.run()
		ui.QueueFunc(func() {
			q.pending = q.pending[1:]
			q.finish(a, output, err)
			q.next()
		})
	}()
}

// The exit status is written by the shell so that the next aerc knows how the
// action ended, even if this one is gone by then.
const actionScript = `sh -c "$1"; rc=$?; echo $rc >"$AERC_ACTION_DIR/exit"; exit $rc`

func (a *action) run() (string, error) {
	stdin, err := os.Open(a.entry.Path("input"))
	if err != nil {
		return "", err
	}
	defer stdin.Close()
	output, err := os.Create(a.entry.Path("output"))
	if err != nil {
		return "", err
	}
	defer output.Close()
	cmd := exec.Command("sh", "-c", actionScript, "aerc-act", a.command)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, output, output
	cmd.Env = append(os.Environ(),
		"AERC_ACTION="+a.id, "AERC_ACTION_DIR="+a.entry.Dir)
	// Closing the terminal must not stop it halfway.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{a.entry.Lock()}
	err = cmd.Run()
	text, _ := a.entry.Read("output")
	return lastLine(text), err
}

func lastLine(output []byte) string {
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func (q *actionQueue) finish(a *action, output string, err error) {
	if e := a.entry.Remove(); e != nil {
		log.Warnf("action %s: %v", a.id, e)
	}
	if err == nil {
		status := fmt.Sprintf("%s done (%s)", a.label, a.what)
		if a.undo != "" {
			if key := app.KeyFor(":undo<enter>"); key != "" {
				status += ". " + key + " undoes it"
			}
		}
		app.PushSuccess(status)
		a.refresh()
		return
	}

	if output == "" {
		output = err.Error()
	}
	app.PushNotice(fmt.Sprintf("%s was NOT saved: %s (%s)", a.label, output, a.what))
	if !a.keep {
		a.store.Release(a.uids)
	}
	q.undoable = slices.DeleteFunc(q.undoable, func(o *action) bool { return o == a })
	// An undo of something that never happened has nothing to do.
	for i, p := range q.pending {
		if p.reverts == a {
			q.drop(i)
			break
		}
	}
	if a.reverts != nil {
		q.undoable = append(q.undoable, a.reverts)
	}
}

// drop removes an action that has not started.
func (q *actionQueue) drop(i int) {
	a := q.pending[i]
	q.pending = slices.Delete(q.pending, i, i+1)
	mode.NoQuitDone()
	if err := a.entry.Remove(); err != nil {
		log.Warnf("action %s: %v", a.id, err)
	}
}

// refresh reads the folder again and only then stops hiding the rows, so that
// a conversation that left the folder never flashes back.
func (a *action) refresh() {
	if a.acct.Store() != a.store {
		a.store.Settle(a.uids)
		return
	}
	a.store.Sort(a.store.GetCurrentSortCriteria(), func(msg types.WorkerMessage) {
		switch msg.(type) {
		case *types.Cancelled:
			// another list is on its way
			a.store.Settle(a.uids)
		case *types.Done, *types.Error, *types.Unsupported:
			a.store.Release(a.uids)
			if a.reverts != nil && a.store.FindIndexByUid(a.uids[0]) >= 0 {
				a.store.Select(a.uids[0])
			}
		}
	})
}

// Undo reverts the last action.
type Undo struct{}

func (Undo) Description() string {
	return "Revert the last :act that has an undo command."
}

func (Undo) Context() commands.CommandContext {
	return commands.MESSAGE_LIST | commands.MESSAGE_VIEWER
}

func (Undo) Aliases() []string {
	return []string{"undo"}
}

func (Undo) Execute(args []string) error {
	return queue.revert()
}

func (q *actionQueue) revert() error {
	if len(q.undoable) == 0 {
		return errors.New("Nothing to undo")
	}
	a := q.undoable[len(q.undoable)-1]
	if i := slices.Index(q.pending, a); i >= 0 && !a.started {
		q.undoable = q.undoable[:len(q.undoable)-1]
		q.drop(i)
		if !a.keep {
			a.store.Release(a.uids)
			a.store.Select(a.uids[0])
		}
		app.PushSuccess(fmt.Sprintf("%s cancelled (%s)", a.label, a.what))
		return nil
	}
	err := q.add(&action{
		id: a.id, label: "Undo " + a.label, what: a.what, command: a.undo,
		input: a.input, uids: a.uids, keep: true,
		store: a.store, acct: a.acct, reverts: a,
	})
	if err == nil {
		q.undoable = q.undoable[:len(q.undoable)-1]
	}
	return err
}

// ReportLostActions tells about actions that a previous aerc left unfinished.
func ReportLostActions() {
	for _, entry := range spool.Orphans(actionKind) {
		var info actionInfo
		raw, err := entry.Read("info.json")
		if err == nil {
			err = json.Unmarshal(raw, &info)
		}
		exit, _ := entry.Read("exit")
		output, _ := entry.Read("output")
		switch status := strings.TrimSpace(string(exit)); {
		case status == "0" || err != nil:
			// saved after aerc was gone, or never queued
		case status == "":
			app.PushNotice(fmt.Sprintf("%s was NOT saved: aerc stopped first. "+
				"Do it again (%s)", info.Label, info.What))
		default:
			app.PushNotice(fmt.Sprintf("%s was NOT saved: %s (%s)",
				info.Label, lastLine(output), info.What))
		}
		if err := entry.Remove(); err != nil {
			log.Warnf("action %s: %v", entry.Dir, err)
		}
	}
}
