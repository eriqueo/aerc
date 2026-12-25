package msg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	listed  lib.Listing // what the user had in front of him
	open    models.UID  // and the message in the viewer
	store   *lib.MessageStore
	acct    *app.AccountView
	reverts *action
	entry   *spool.Entry
	started bool

	chosen   []*models.MessageInfo // one per conversation
	fetching int                   // headers that are still on their way
	err      error                 // why it cannot run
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
	// Messages that an earlier command found in a conversation and that were not
	// new. That command changed them all, so the database cannot tell any more.
	known []byte
	acted bool // since aerc was started
}

var queue actionQueue

func init() {
	mode.CanUndo = func() bool { return len(queue.undoable) > 0 }
}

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
	act := &action{
		label: a.Label, command: a.Command, undo: a.Undo, keep: a.Keep,
		listed: store.Listed(), store: store, acct: acct,
	}
	if act.label == "" {
		act.label, _, _ = strings.Cut(a.Command, " ")
	}
	mv, inViewer := h.msgProvider.(*app.MessageViewer)
	if inViewer {
		// A sync may have sorted the open message into another folder.
		info, err := mv.SelectedMessage()
		if err != nil {
			return err
		}
		act.open = info.Uid
		act.collect([]models.UID{info.Uid}, info)
	} else {
		uids, err := h.markedOrSelectedUids()
		if err != nil {
			return err
		}
		act.collect(uids, nil)
	}
	if err := queue.add(act); err != nil {
		app.PushNotice(err.Error()) // must not be missed: nothing happened
		return nil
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

// collect picks one message per conversation. Its headers identify the
// conversation, so no body has to be read and any number of them fits. The
// headers of a folded conversation may not have been loaded yet.
func (a *action) collect(uids []models.UID, open *models.MessageInfo) {
	seen := make(map[models.UID]bool)
	for _, uid := range uids {
		if seen[uid] {
			continue
		}
		conversation := a.store.Conversation(uid)
		pick := open
		for _, m := range append([]models.UID{uid}, conversation...) {
			if info := a.store.Messages[m]; pick == nil && usable(info) {
				pick = info
			}
		}
		if pick == nil {
			pick = &models.MessageInfo{Uid: uid}
			a.fetching++
		}
		for _, m := range conversation {
			seen[m] = true
			a.uids = append(a.uids, m)
		}
		a.chosen = append(a.chosen, pick)
	}
}

func usable(info *models.MessageInfo) bool {
	return info != nil && info.Error == nil &&
		info.RFC822Headers != nil && info.Envelope != nil
}

// fetch loads what collect did not find, whatever happens to the list. Until
// then the action keeps its place in the queue.
func (a *action) fetch(done func()) {
	index := make(map[models.UID]int)
	var missing []models.UID
	for i, info := range a.chosen {
		if !usable(info) {
			index[info.Uid] = i
			missing = append(missing, info.Uid)
		}
	}
	a.store.LoadHeaders(missing, func(msg types.WorkerMessage) {
		switch msg := msg.(type) {
		case *types.MessageInfo:
			if i, ok := index[msg.Info.Uid]; ok {
				a.chosen[i] = msg.Info
			}
			return
		case *types.Error:
			a.err = msg.Error
		}
		if a.fetching > 0 {
			a.fetching = 0
			if a.err == nil {
				a.err = a.write()
			}
			done()
		}
	})
}

// write stores what the command reads.
func (a *action) write() error {
	var buf bytes.Buffer
	for _, info := range a.chosen {
		if !usable(info) {
			return errors.New("this mail is no longer in the mailbox")
		}
		if len(a.chosen) > 1 {
			buf.WriteString("From aerc Thu Jan  1 00:00:00 1970\n")
		}
		err := textproto.WriteHeader(&buf, info.RFC822Headers.Header.Header)
		if err != nil {
			return err
		}
	}
	a.input = buf.Bytes()
	a.what = a.describe()
	return a.save()
}

func (a *action) describe() string {
	if len(a.chosen) > 1 {
		return fmt.Sprintf("%d conversations, %d messages", len(a.chosen), len(a.uids))
	}
	what := "conversation, 1 message"
	if len(a.uids) > 1 {
		what = fmt.Sprintf("conversation, %d messages", len(a.uids))
	}
	if usable(a.chosen[0]) {
		what += ": " + a.chosen[0].Envelope.Subject
	}
	return what
}

// save makes the entry complete: what to say about it, the messages for the
// command, and which messages the user had in front of him.
func (a *action) save() error {
	info, err := json.Marshal(actionInfo{a.label, a.what})
	if err != nil {
		return err
	}
	if err = a.entry.Write("info.json", info); err != nil {
		return err
	}
	var seen strings.Builder
	if a.open != "" {
		seen.WriteString(string(a.open) + "\n")
	}
	// The other rows do not matter, and there may be very many.
	mine := make(map[models.UID]bool, len(a.uids))
	for _, uid := range a.uids {
		mine[uid] = true
	}
	for _, uid := range a.listed.Uids {
		if mine[uid] {
			seen.WriteString(string(uid) + "\n")
		}
	}
	for _, uid := range a.listed.Hidden {
		seen.WriteString(string(uid) + "\n")
	}
	if err = a.entry.Write("seen", []byte(seen.String())); err != nil {
		return err
	}
	if err = a.entry.Write("revision", []byte(a.listed.Revision)); err != nil {
		return err
	}
	return a.entry.Write("input", a.input)
}

func (q *actionQueue) add(a *action) error {
	entry, err := spool.Create(actionKind)
	if err != nil {
		return fmt.Errorf("%s not started: %w", a.label, err)
	}
	a.entry = entry
	switch {
	case a.fetching > 0:
		a.what = a.describe()
		err = a.save()
	case a.input == nil:
		err = a.write()
	default:
		err = a.save()
	}
	if err != nil {
		_ = entry.Remove()
		return fmt.Errorf("%s not started: %w", a.label, err)
	}
	if a.id == "" {
		a.id = entry.ID()
	}
	q.pending = append(q.pending, a)
	if a.undo != "" {
		q.undoable = append(q.undoable, a)
		q.acted = true
	}
	// A running action finishes on its own if aerc quits. One that still
	// waits for its turn would not.
	mode.NoQuit(mode.Saving)
	app.PushStatus(fmt.Sprintf("%s: %s", a.label, a.what), 10*time.Second)
	if a.fetching > 0 {
		a.fetch(q.next)
	}
	q.next()
	return nil
}

func (q *actionQueue) next() {
	if len(q.pending) == 0 || q.pending[0].started || q.pending[0].fetching > 0 {
		return
	}
	a := q.pending[0]
	a.started = true
	if a.err == nil && a.reverts == nil && len(q.known) > 0 {
		seen, err := a.entry.Read("seen")
		if err == nil {
			err = a.entry.Write("seen", append(seen, q.known...))
		}
		if err != nil {
			log.Warnf("action %s: %v", a.id, err)
		}
	}
	mode.NoQuitDone(mode.Saving)
	go func() {
		defer log.PanicHandler()
		output, err := "", a.err
		if err == nil {
			// See the documentation of :act for the files in AERC_ACTION_DIR.
			output, err = a.entry.Run([]string{
				"AERC_ACTION=" + a.id, "AERC_ACTION_DIR=" + a.entry.Dir,
			}, "sh", "-c", a.command)
		}
		ui.QueueFunc(func() {
			q.pending = q.pending[1:]
			q.finish(a, output, err)
			q.next()
		})
	}()
}

func lastLine(output string) string {
	return strings.TrimSpace(output[strings.LastIndex(output, "\n")+1:])
}

func (q *actionQueue) finish(a *action, output string, err error) {
	notice, _ := a.entry.Read("notice")
	if output = lastLine(output); err != nil && output == "" {
		output = err.Error()
		// Maybe the command could not say more.
		if e := a.entry.Write("check", make([]byte, 4096)); e != nil {
			output = e.Error()
		}
	}
	if known, _ := a.entry.Read("known"); len(known) > 0 {
		q.known = append(append(q.known, known...), '\n')
	}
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
		if len(notice) > 0 {
			app.PushNotice(fmt.Sprintf("%s: %s", a.label, notice))
		}
		a.refresh()
		return
	}

	if errors.Is(err, spool.ErrUnknown) {
		// It can be undone or repeated, whatever happened.
		app.PushNotice(fmt.Sprintf("%s: nobody knows whether it was saved, check it "+
			"in the list: %s (%s)", a.label, output, a.what))
		if a.reverts != nil {
			q.undoable = append(q.undoable, a.reverts)
		}
		a.refresh()
		return
	}
	app.PushNotice(fmt.Sprintf("%s was NOT saved: %s (%s)", a.label, output, a.what))
	if !a.keep {
		a.store.Release(a.uids)
	}
	if a.acct.Store() == a.store {
		// The reason may be mail that is not in the list yet.
		a.store.Sort(a.store.GetCurrentSortCriteria(), nil)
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
	mode.NoQuitDone(mode.Saving)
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
	if len(q.undoable) == 0 && !q.acted {
		return errors.New("Nothing to undo: undo works only until aerc closes")
	}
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
	} else {
		app.PushNotice(err.Error())
	}
	return nil
}

// ReportLostActions tells about actions that a previous aerc left unfinished:
// now, or when one that is still running ends.
func ReportLostActions() {
	lost, _ := spool.Recover(actionKind, func(entry *spool.Entry) {
		ui.QueueFunc(func() { reportLost(entry) })
	})
	for _, entry := range lost {
		reportLost(entry)
	}
}

func reportLost(entry *spool.Entry) {
	var info actionInfo
	raw, err := entry.Read("info.json")
	if err == nil {
		err = json.Unmarshal(raw, &info)
	}
	notice, _ := entry.Read("notice")
	switch status := entry.Status(); {
	case err != nil:
		// never queued
	case status == spool.Succeeded && len(notice) > 0:
		app.PushNotice(fmt.Sprintf("%s: %s", info.Label, notice))
	case status == spool.Succeeded:
	case status == spool.Failed:
		app.PushNotice(fmt.Sprintf("%s was NOT saved: %s (%s)",
			info.Label, lastLine(entry.Output()), info.What))
	case status == spool.Unknown:
		app.PushNotice(fmt.Sprintf("%s was interrupted. Check whether it was saved (%s)",
			info.Label, info.What))
	default:
		app.PushNotice(fmt.Sprintf("%s was NOT saved: aerc stopped first. "+
			"Do it again (%s)", info.Label, info.What))
	}
	if err := entry.Remove(); err != nil {
		log.Warnf("action %s: %v", entry.Dir, err)
	}
}
