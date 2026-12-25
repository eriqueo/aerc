package app

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"testing"
	"time"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
	"git.sr.ht/~rjarry/go-opt/v2"
	"git.sr.ht/~rockorager/vaxis"
)

func TestMainThreadIPCHandlerQueuesCommand(t *testing.T) {
	wantArgs := []string{":reload"}
	wantErr := errors.New("command result")
	queued := make(chan func(), 1)
	called := make(chan []string, 1)

	handler := mainThreadIPCHandler{
		queue: func(callback func()) {
			queued <- callback
		},
		command: func(args []string) error {
			called <- args
			return wantErr
		},
	}

	result := make(chan error, 1)
	go func() {
		result <- handler.Command(wantArgs)
	}()

	var callback func()
	select {
	case callback = <-queued:
	case <-time.After(time.Second):
		t.Fatal("IPC command was not queued")
	}

	select {
	case <-called:
		t.Fatal("IPC command ran before the main-loop callback")
	default:
	}

	callback()

	select {
	case gotArgs := <-called:
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Fatalf("command args = %q, want %q", gotArgs, wantArgs)
		}
	case <-time.After(time.Second):
		t.Fatal("queued IPC command did not run")
	}

	select {
	case gotErr := <-result:
		if !errors.Is(gotErr, wantErr) {
			t.Fatalf("command error = %v, want %v", gotErr, wantErr)
		}
	case <-time.After(time.Second):
		t.Fatal("IPC handler did not return the command result")
	}
}

func TestIPCHandlerUsesMainThreadQueue(t *testing.T) {
	old := aerc.cmd
	t.Cleanup(func() { aerc.cmd = old })
	ran := make(chan string, 1)
	aerc.cmd = func(cmd string, _ *config.AccountConfig, _ *models.MessageInfo) error {
		ran <- cmd
		return nil
	}
	handler := IPCHandler()
	result := make(chan error, 1)
	go func() { result <- handler.Command([]string{":archive flat"}) }()

	var callback func()
	select {
	case callback = <-ui.Callbacks:
	case <-time.After(time.Second):
		t.Fatal("IPC command did not reach the UI queue")
	}
	if len(ran) != 0 {
		t.Fatal("IPC command ran outside the main loop")
	}
	callback()
	select {
	case got := <-ran:
		if got != ":archive flat" {
			t.Fatalf("ran %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the queued IPC command never ran")
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the IPC caller got no answer")
	}
}

func TestFailedOpenCanBeRetried(t *testing.T) {
	for name, failure := range map[string]func(types.Message) types.WorkerMessage{
		"error": func(m types.Message) types.WorkerMessage {
			return &types.Error{Message: m, Error: errors.New("no such folder")}
		},
		"cancelled": func(m types.Message) types.WorkerMessage { return &types.Cancelled{Message: m} },
	} {
		t.Run(name, func(t *testing.T) {
			acct, dirs := selectionAccount(t)
			oldStatus, oldUi := aerc.statusline, *config.Ui
			t.Cleanup(func() { aerc.statusline, *config.Ui = oldStatus, oldUi })
			aerc.statusline = &StatusLine{}
			config.Ui.StyleSetName, config.Ui.StyleSetDirs = "default", []string{"../stylesets"}
			if err := config.Ui.LoadStyle(); err != nil {
				t.Fatal(err)
			}
			calls := 0
			dirs.Open("Inbox", "", 0, func(types.WorkerMessage) { calls++ }, false)
			open := selectionAction(t, acct.worker)
			acct.onMessage(failure(types.RespondTo(open)))
			if dirs.IsOpening() || calls != 1 {
				t.Fatalf("after failure: opening=%v callbacks=%d", dirs.IsOpening(), calls)
			}
			// A folder still marked as opening would suppress the default folder.
			acct.onMessage(&types.Done{Message: types.RespondTo(&types.ListDirectories{})})
			retry := selectionAction(t, acct.worker)
			if retry.Directory != "Inbox" {
				t.Fatalf("retry opened %q", retry.Directory)
			}
			acct.onMessage(&types.Done{Message: types.RespondTo(retry)})
		})
	}
}

// chordKeys feeds keys to the real event handler with g-prefixed bindings and
// returns the commands that ran.
func chordKeys(t *testing.T, keys ...vaxis.Key) []string {
	t.Helper()
	oldAerc, oldBinds, oldUi := aerc, *config.Binds, *config.Ui
	t.Cleanup(func() {
		aerc.hideWhichKey()
		aerc, *config.Binds, *config.Ui = oldAerc, oldBinds, oldUi
	})
	binds := config.NewKeyBindings()
	binds.ExKey = config.KeyStroke{Key: ':'}
	for in, out := range map[string]string{
		"gda": ":delete all<Enter>", "gdd": ":delete<Enter>", "ga": ":archive<Enter>", "a": ":read<Enter>",
	} {
		b, err := config.ParseBinding(in, out, "")
		if err != nil {
			t.Fatal(err)
		}
		binds.Add(b)
	}
	config.Binds.Global = binds
	config.Ui.WhichKey = true
	config.Ui.WhichKeyDelay = time.Hour
	config.Ui.CompletionMinChars = config.MANUAL_COMPLETE
	config.Ui.StyleSetName, config.Ui.StyleSetDirs = "default", []string{"../stylesets"}
	if err := config.Ui.LoadStyle(); err != nil {
		t.Fatal(err)
	}

	var ran []string
	aerc = Aerc{
		tabs:       ui.NewTabs(func(ui.Drawable) *config.UIConfig { return config.Ui }),
		prompts:    ui.NewStack(config.Ui),
		statusbar:  ui.NewStack(config.Ui),
		statusline: &StatusLine{},
		cmd: func(cmd string, _ *config.AccountConfig, _ *models.MessageInfo) error {
			ran = append(ran, cmd)
			return nil
		},
	}
	for _, key := range keys {
		aerc.Event(key)
		if shown := !aerc.whichKeyAt.IsZero(); shown != (len(aerc.pendingKeys) > 0) {
			t.Fatalf("popover armed=%v with %d pending keys", shown, len(aerc.pendingKeys))
		}
	}
	return ran
}

// Fast typing: the keys after a binding that opens a prompt arrive before the
// prompt could be drawn. They must not run as commands on the message list.
func TestKeysTypedBeforeAPromptIsDrawnGoToThePrompt(t *testing.T) {
	key := func(r rune) vaxis.Key { return vaxis.Key{Keycode: r, Text: string(r)} }
	chordKeys(t) // sets up aerc and restores it
	var ran []string
	var answer string
	aerc.cmd = func(cmd string, _ *config.AccountConfig, _ *models.MessageInfo) error {
		if ran = append(ran, cmd); cmd == "delete" {
			PushPrompt(NewPrompt("Sure?", func(text string) { answer = text },
				func(context.Context, string) ([]opt.Completion, string) { return nil, "" }))
		}
		return nil
	}
	for _, k := range []vaxis.Key{
		key('g'), key('d'), key('d'), key('a'), key('a'), {Keycode: vaxis.KeyEnter}, key('a'),
	} {
		aerc.Event(k)
	}
	if want := []string{"delete", "read"}; answer != "aa" || !reflect.DeepEqual(ran, want) {
		t.Fatalf("answer %q, ran %q, want the first two keys to be the answer", answer, ran)
	}
}

func TestHeldKeysGoToWhatOpens(t *testing.T) {
	key := func(r rune) vaxis.Key { return vaxis.Key{Keycode: r, Text: string(r)} }
	old := holdLimit
	t.Cleanup(func() { holdLimit = old })
	chordKeys(t)
	var ran []string
	aerc.cmd = func(cmd string, _ *config.AccountConfig, _ *models.MessageInfo) error {
		ran = append(ran, cmd)
		return nil
	}
	release := HoldKeys()
	aerc.Event(key('g'))
	aerc.Event(key('a'))
	aerc.Event(key('a'))
	if len(ran) != 0 {
		t.Fatalf("ran %q while the command was still opening something", ran)
	}
	release()
	release() // a command may end twice
	aerc.Event(key('a'))
	if want := []string{"archive", "read", "read"}; !reflect.DeepEqual(ran, want) {
		t.Fatalf("ran %q, want %q", ran, want)
	}

	// Nothing ever opens: the keys were not meant for the list.
	ran, holdLimit = nil, time.Millisecond
	HoldKeys()
	aerc.Event(key('a'))
	select {
	case callback := <-ui.Callbacks:
		callback()
	case <-time.After(5 * time.Second):
		t.Fatal("the keyboard stays blocked")
	}
	if len(ran) != 0 {
		t.Fatalf("ran %q on the message list", ran)
	}
	if aerc.Event(key('a')); len(ran) != 1 {
		t.Fatal("the keyboard stays blocked")
	}
}

func TestTerminalKeepsKeysTypedBeforeItStarts(t *testing.T) {
	term, err := NewTerminal(exec.Command("cat"))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range "ab" {
		if !term.Event(vaxis.Key{Keycode: r, Text: string(r)}) {
			t.Fatal("key was not taken")
		}
	}
	if len(term.early) != 2 {
		t.Fatalf("%d keys kept for the program, want 2", len(term.early))
	}
}

func TestNoActionWhileTheFolderIsOpening(t *testing.T) {
	acct, dirs := selectionAccount(t)
	dirs.Open("Inbox", "", 0, nil, false)
	open := selectionAction(t, acct.worker)
	if _, err := acct.SelectedMessage(); !errors.Is(err, errListChanging) {
		t.Errorf("message: %v", err)
	}
	if _, err := acct.MarkedMessages(); !errors.Is(err, errListChanging) {
		t.Errorf("marked: %v", err)
	}
	acct.onMessage(&types.Done{Message: types.RespondTo(open)})
}

func TestBackspaceStepsBackOneKeyOfAChord(t *testing.T) {
	key := func(r rune) vaxis.Key { return vaxis.Key{Keycode: r, Text: string(r)} }
	back := vaxis.Key{Keycode: vaxis.KeyBackspace}
	for name, test := range map[string]struct {
		keys []vaxis.Key
		want []string
	}{
		"plain chord":          {[]vaxis.Key{key('g'), key('d'), key('d')}, []string{"delete"}},
		"one level":            {[]vaxis.Key{key('g'), key('d'), back, key('a')}, []string{"archive"}},
		"back to nothing":      {[]vaxis.Key{key('g'), back, key('a')}, []string{"read"}},
		"ctrl key is no chord": {[]vaxis.Key{{Keycode: 'g', Modifiers: vaxis.ModCtrl}, key('a')}, []string{"read"}},
		"modified backspace aborts": {
			[]vaxis.Key{key('g'), key('d'), {Keycode: vaxis.KeyBackspace, Modifiers: vaxis.ModCtrl}, key('a')},
			[]string{"read"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := chordKeys(t, test.keys...); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("ran %q, want %q", got, test.want)
			}
		})
	}
}

// The popover tells the user what the next key does, so a wrong label can make
// them delete or archive by mistake.
func TestWhichKeyLabelsNextKey(t *testing.T) {
	var matches []*config.Binding
	for _, b := range [][3]string{
		{"gda", ":delete all<Enter>", ""}, {"gdd", ":delete<Enter>", ""}, {"gxx", ":x<Enter>", ""},
		{"ga", ":archive flat", ""}, {"gu", ":unsubscribe<Enter>", "leave list"},
		{"gs", ":term /nix/store/abc/bin/sync now<Enter>", ""}, {"g", ":first<Enter>", ""},
	} {
		binding, err := config.ParseBinding(b[0], b[1], b[2])
		if err != nil {
			t.Fatal(err)
		}
		matches = append(matches, binding)
	}
	wk := newWhichKey(&config.UIConfig{WhichKeyGroups: map[string]string{"d": "delete"}}, matches, 1)
	want := []whichKeyEntry{
		{"a", "archive flat", false},
		{"d", "delete +2", true},
		{"s", "term sync", false},
		{"u", "leave list", false},
		{"x", "+1", true},
	}
	if !reflect.DeepEqual(wk.entries, want) {
		t.Fatalf("entries = %+v, want %+v", wk.entries, want)
	}
}

// Selection tests use the real action queue and response callback owner. Only
// the backend is withheld: the test chooses when an OpenDirectory completes.
func selectionAccount(t *testing.T) (*AccountView, *DirectoryList) {
	t.Helper()
	oldTabs, oldDelay := aerc.tabs, config.Ui.DirListDelay
	aerc.tabs = ui.NewTabs(func(ui.Drawable) *config.UIConfig { return config.Ui })
	config.Ui.DirListDelay = 0
	worker := types.NewWorker("synthetic")
	worker.Backend = selectionBackend{}
	dirs := &DirectoryList{
		acctConf: &config.AccountConfig{Name: "synthetic", Default: "Inbox"},
		store:    lib.NewDirStore(), worker: worker,
		spinner: &Spinner{frame: -1},
	}
	dirs.NewContext()
	for _, name := range []string{"Inbox", "thread:0000000000000001", "thread:0000000000000002"} {
		store := lib.NewMessageStore(worker, name,
			func() *config.UIConfig { return config.Ui }, nil, nil, nil, nil, nil, nil, nil)
		dirs.SetMsgStore(&models.Directory{Name: name}, store)
	}
	acct := &AccountView{
		acct: dirs.acctConf, worker: worker, dirlist: dirs,
		msglist: &MessageList{spinner: &Spinner{frame: -1}, isInitalizing: true},
	}
	t.Cleanup(func() {
		dirs.cancel()
		// A FIFO sentinel drains sorting actions and their callbacks without
		// leaving the real worker queue's sender blocked after the test.
		end := &types.Disconnect{}
		worker.PostAction(end, nil)
		deadline := time.After(time.Second)
		for {
			select {
			case callback := <-ui.Callbacks:
				callback()
			case action := <-worker.Actions():
				if action == end {
					aerc.tabs, config.Ui.DirListDelay = oldTabs, oldDelay
					return
				}
				worker.ProcessMessage(&types.Cancelled{Message: types.RespondTo(action)})
			case <-deadline:
				t.Error("test worker queue did not drain")
				aerc.tabs, config.Ui.DirListDelay = oldTabs, oldDelay
				return
			}
		}
	})
	return acct, dirs
}

func selectionAction(t *testing.T, worker *types.Worker) *types.OpenDirectory {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case callback := <-ui.Callbacks:
			callback()
		case action := <-worker.Actions():
			if open, ok := action.(*types.OpenDirectory); ok {
				return open
			}
			// Complete incidental sorting through the real callback retirement.
			worker.ProcessMessage(&types.Done{Message: types.RespondTo(action)})
		case <-deadline:
			t.Fatal("selection did not issue an OpenDirectory action")
		}
	}
}

func assertOpenRetired(t *testing.T, worker *types.Worker, action *types.OpenDirectory) {
	t.Helper()
	// No new diagnostic API is needed for this resource-lifecycle assertion.
	id := reflect.ValueOf(action).Elem().FieldByName("Message").FieldByName("id").Int()
	worker.Lock()
	registered := reflect.ValueOf(worker).Elem().FieldByName("actionCallbacks").MapIndex(reflect.ValueOf(id)).IsValid()
	worker.Unlock()
	if registered {
		t.Fatal("terminal OpenDirectory callback was not retired")
	}
}

func TestPendingQuerySurvivesInitialDirectoryListing(t *testing.T) {
	acct, dirs := selectionAccount(t)
	const query = "thread:0000000000000001"
	dirs.Open(query, query, 0, nil, true) // Query.Execute's actual production seam.
	open := selectionAction(t, acct.worker)
	acct.onMessage(&types.Done{Message: types.RespondTo(&types.ListDirectories{})})
	if open.Context.Err() != nil {
		t.Fatal("initial listing canceled the explicit query and scheduled the default folder")
	}
	acct.onMessage(&types.Done{Message: types.RespondTo(open)})
	if dirs.Selected() != query {
		t.Fatalf("selected %q, want explicit query %q", dirs.Selected(), query)
	}
	assertOpenRetired(t, acct.worker, open)
}

func TestStaleDefaultCompletionCannotReplaceQueryOrRunCallback(t *testing.T) {
	acct, dirs := selectionAccount(t)
	oldCallbacks, currentCallbacks := 0, 0
	dirs.Open("Inbox", "", 0, func(types.WorkerMessage) { oldCallbacks++ }, false)
	old := selectionAction(t, acct.worker)
	const query = "thread:0000000000000001"
	dirs.Open(query, query, 0, func(types.WorkerMessage) { currentCallbacks++ }, true)
	current := selectionAction(t, acct.worker)
	if !errors.Is(old.Context.Err(), context.Canceled) {
		t.Fatal("new query did not cancel the older default context")
	}
	// The backend may have passed its cancellation check before the newer
	// intent. Completion still must not run old callbacks or select Inbox.
	acct.onMessage(&types.Done{Message: types.RespondTo(old)})
	if oldCallbacks != 0 || dirs.Selected() == "Inbox" {
		t.Fatalf("stale completion selected %q, callback calls=%d", dirs.Selected(), oldCallbacks)
	}
	assertOpenRetired(t, acct.worker, old)
	acct.onMessage(&types.Done{Message: types.RespondTo(current)})
	if currentCallbacks != 1 || dirs.Selected() != query {
		t.Fatalf("current completion selected %q, callback calls=%d", dirs.Selected(), currentCallbacks)
	}
	assertOpenRetired(t, acct.worker, current)
	acct.worker.ProcessMessage(&types.Done{Message: types.RespondTo(current)})
	if currentCallbacks != 1 {
		t.Fatal("retired callback ran twice")
	}
}

func TestNormalStartupStillOpensDefaultDirectory(t *testing.T) {
	acct, dirs := selectionAccount(t)
	acct.onMessage(&types.Done{Message: types.RespondTo(&types.ListDirectories{})})
	open := selectionAction(t, acct.worker)
	if open.Directory != "Inbox" || open.Query != "" || open.Context.Err() != nil {
		t.Fatalf("normal startup action: %+v", open)
	}
	acct.onMessage(&types.Done{Message: types.RespondTo(open)})
	if dirs.Selected() != "Inbox" {
		t.Fatalf("normal startup selected %q", dirs.Selected())
	}
	assertOpenRetired(t, acct.worker, open)
}

func TestReadyDefaultDispatchCannotSupersedeNewQuery(t *testing.T) {
	acct, dirs := selectionAccount(t)
	dirs.Open("Inbox", "", 0, nil, false)
	var dispatch func()
	select {
	case dispatch = <-ui.Callbacks:
	case <-time.After(time.Second):
		t.Fatal("default timer did not queue its UI dispatch")
	}
	// The old timer is ready, but its dispatch has not run on the UI loop.
	// A new explicit query cancels it before that decision point.
	const query = "thread:0000000000000001"
	dirs.Open(query, query, 0, nil, true)
	dispatch()
	open := selectionAction(t, acct.worker)
	if open.Directory != query || open.Context.Err() != nil {
		t.Fatalf("old default dispatched after query intent: %+v", open)
	}
	acct.onMessage(&types.Done{Message: types.RespondTo(open)})
	assertOpenRetired(t, acct.worker, open)
}

func TestSameFolderForcedQueryKeepsItsPendingContext(t *testing.T) {
	acct, dirs := selectionAccount(t)
	const name = "thread:0000000000000001"
	dirs.Open(name, "tag:old", 0, nil, true)
	old := selectionAction(t, acct.worker)
	dirs.Open(name, "tag:new", 0, nil, true)
	current := selectionAction(t, acct.worker)
	acct.onMessage(&types.Done{Message: types.RespondTo(&types.ListDirectories{})})
	if current.Context.Err() != nil || current.Query != "tag:new" || !current.Force {
		t.Fatal("folder listing replaced the forced query's current context")
	}
	acct.onMessage(&types.Done{Message: types.RespondTo(old)})
	assertOpenRetired(t, acct.worker, old)
	acct.onMessage(&types.Done{Message: types.RespondTo(current)})
	assertOpenRetired(t, acct.worker, current)
	if dirs.Selected() != name {
		t.Fatalf("selected %q, want %q", dirs.Selected(), name)
	}
}

func TestStaleCancellationDoesNotClearNewSelection(t *testing.T) {
	acct, dirs := selectionAccount(t)
	callbacks := 0
	dirs.Open("Inbox", "", 0, func(types.WorkerMessage) { callbacks++ }, false)
	old := selectionAction(t, acct.worker)
	const query = "thread:0000000000000001"
	dirs.Open(query, query, 0, nil, true)
	current := selectionAction(t, acct.worker)
	acct.onMessage(&types.Cancelled{Message: types.RespondTo(old)})
	if callbacks != 0 || dirs.selecting != query || !dirs.IsOpening() {
		t.Fatal("stale cancellation changed the newer selection")
	}
	assertOpenRetired(t, acct.worker, old)
	acct.onMessage(&types.Done{Message: types.RespondTo(current)})
	assertOpenRetired(t, acct.worker, current)
}

// No account/backend is started; only the directory tree's separator is used.
type selectionBackend struct{}

func (selectionBackend) Run()                               { panic("selection tests must not start a backend") }
func (selectionBackend) Capabilities() *models.Capabilities { return &models.Capabilities{} }
func (selectionBackend) PathSeparator() string              { return "/" }

func TestDirectoryTreePreservesPendingQueryAndRetiresStaleCallback(t *testing.T) {
	acct, dirs := selectionAccount(t)
	acct.dirlist = NewDirectoryTree(dirs)
	staleCalls := 0
	acct.dirlist.Open("Inbox", "", 0, func(types.WorkerMessage) { staleCalls++ }, false)
	old := selectionAction(t, acct.worker)
	const query = "thread:0000000000000001"
	acct.dirlist.Open(query, query, 0, nil, true)
	current := selectionAction(t, acct.worker)
	acct.onMessage(&types.Done{Message: types.RespondTo(&types.ListDirectories{})})
	if current.Context.Err() != nil {
		t.Fatal("tree listing canceled pending query")
	}
	acct.onMessage(&types.Done{Message: types.RespondTo(old)})
	if staleCalls != 0 || acct.dirlist.Selected() == "Inbox" {
		t.Fatal("stale tree callback/selection applied")
	}
	assertOpenRetired(t, acct.worker, old)
	acct.onMessage(&types.Done{Message: types.RespondTo(current)})
	want, _ := dirs.MsgStore(query)
	if acct.dirlist.Selected() != query || acct.Store() != want {
		t.Fatal("tree query did not become the selected store")
	}
	assertOpenRetired(t, acct.worker, current)
}

func TestDirectoryTreeNormalStartupAndLaterNavigation(t *testing.T) {
	acct, dirs := selectionAccount(t)
	acct.dirlist = NewDirectoryTree(dirs)
	acct.onMessage(&types.Done{Message: types.RespondTo(&types.ListDirectories{})})
	initial := selectionAction(t, acct.worker)
	if initial.Directory != "Inbox" {
		t.Fatalf("tree default = %q", initial.Directory)
	}
	acct.onMessage(&types.Done{Message: types.RespondTo(initial)})
	const query = "thread:0000000000000002"
	acct.dirlist.Open(query, query, 0, nil, true)
	next := selectionAction(t, acct.worker)
	acct.onMessage(&types.Done{Message: types.RespondTo(next)})
	if acct.dirlist.Selected() != query || dirs.Previous() != "Inbox" || dirs.IsOpening() {
		t.Fatal("tree navigation state was not preserved")
	}
	assertOpenRetired(t, acct.worker, initial)
	assertOpenRetired(t, acct.worker, next)
}

func TestPendingNavigationDoesNotRestartStartupState(t *testing.T) {
	acct, dirs := selectionAccount(t)
	acct.onMessage(&types.Done{Message: types.RespondTo(&types.ListDirectories{})})
	initial := selectionAction(t, acct.worker)
	acct.onMessage(&types.Done{Message: types.RespondTo(initial)})
	acct.newConn = false // Startup mail check has already completed.
	const query = "thread:0000000000000001"
	dirs.Open(query, query, 0, nil, true)
	current := selectionAction(t, acct.worker)
	acct.onMessage(&types.Done{Message: types.RespondTo(&types.ListDirectories{})})
	if acct.newConn || acct.msglist.isInitalizing || current.Context.Err() != nil {
		t.Fatal("listing during later navigation restarted startup state")
	}
	acct.onMessage(&types.Done{Message: types.RespondTo(current)})
	assertOpenRetired(t, acct.worker, current)
}

func TestVirtualDirectoryContextCancelsPendingOpen(t *testing.T) {
	acct, dirs := selectionAccount(t)
	dirs.Open("Inbox", "", 0, nil, false)
	old := selectionAction(t, acct.worker)
	// DirectoryTree.selectIndex uses NewContext without Open for virtual nodes.
	dirs.NewContext()
	if dirs.IsOpening() || old.Context.Err() == nil {
		t.Fatal("virtual directory kept the canceled open marked pending")
	}
	acct.onMessage(&types.Cancelled{Message: types.RespondTo(old)})
	assertOpenRetired(t, acct.worker, old)
}
