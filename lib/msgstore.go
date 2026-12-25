package lib

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"time"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib/iterator"
	"git.sr.ht/~rjarry/aerc/lib/marker"
	"git.sr.ht/~rjarry/aerc/lib/sort"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

// Accesses to fields must be guarded by MessageStore.Lock/Unlock
type MessageStore struct {
	sync.Mutex
	Name     string
	Deleted  map[models.UID]any
	Messages map[models.UID]*models.MessageInfo
	Sorting  bool

	ui func() *config.UIConfig

	// ctx is given by the directory lister
	ctx context.Context

	// Ordered list of known UIDs
	uids    []models.UID
	threads []*types.Thread

	// The folder as the backend reported it, before the messages hidden by a
	// pending action were taken out. See Withhold.
	reported        []models.UID
	reportedThreads []*types.Thread
	withheld        map[models.UID]any
	// The same before the user set a filter.
	unfiltered []models.UID
	// The database revision when the user opened the folder, see Listing. It does
	// not follow the updates that come on their own.
	since  string
	opened bool // and the list is still on its way
	// What the user had in front of him when the list was last on screen.
	drawn *Listing
	// The user asked for another list, or for the cursor to go to a search
	// result, and does not see it yet. See Changing.
	replacing bool
	searching int
	settled   map[models.UID]any

	// Visible UIDs
	scrollOffset int
	scrollLen    int

	selectedUid   models.UID
	bodyCallbacks map[models.UID][]func(*types.FullMessage)

	// marking
	marker marker.Marker

	// Search/filter results
	results     []models.UID
	resultSet   map[models.UID]struct{}
	resultIndex int
	filter      *types.SearchCriteria

	// where to put the cursor on the next list update
	cursorHint cursorHint
	// identifies the latest list request
	sortSeq int
	// stops the latest list request, which was for fetchFilter
	cancelFetch context.CancelFunc
	fetchFilter *types.SearchCriteria

	sortCriteria []*types.SortCriterion
	sortDefault  []*types.SortCriterion

	threadedView  bool
	threadContext bool
	buildThreads  bool
	builder       *ThreadBuilder

	directoryContentsLoaded bool

	// Map of uids we've asked the worker to fetch
	onUpdate       func(store *MessageStore) // TODO: multiple onUpdate handlers
	onUpdateDirs   func()
	pendingBodies  map[models.UID]any
	pendingHeaders map[models.UID]any
	worker         *types.Worker

	needsFlags         []models.UID
	fetchFlagsDebounce *time.Timer
	fetchFlagsDelay    time.Duration

	triggerNewEmail        func(*models.MessageInfo)
	triggerDirectoryChange func()
	triggerMailDeleted     func()
	triggerMailAdded       func(string)
	triggerTagModified     func([]string, []string, []string)
	triggerFlagChanged     func(string)

	threadBuilderDebounce *time.Timer
	threadCallback        func()

	// threads mutex protects the store.threads and store.threadCallback
	threadsMutex sync.Mutex

	iterFactory iterator.Factory
	onSelect    func(*models.MessageInfo)
}

const MagicUid = models.UID("")

type cursorHint int

const (
	// keep the selected message, or its closest neighbour if it is gone
	cursorKeep cursorHint = iota
	// keep the selected message, or go to the first message if it is gone
	cursorKeepOrFirst
	// go to the first message
	cursorFirst
)

func NewMessageStore(worker *types.Worker, name string,
	ui func() *config.UIConfig,
	triggerNewEmail func(*models.MessageInfo),
	triggerDirectoryChange func(), triggerMailDeleted func(),
	triggerMailAdded func(string), triggerTagModified func([]string, []string, []string),
	triggerFlagChanged func(string),
	onSelect func(*models.MessageInfo),
) *MessageStore {
	return &MessageStore{
		Name:     name,
		Deleted:  make(map[models.UID]any),
		Messages: make(map[models.UID]*models.MessageInfo),

		ui: ui,

		ctx: context.Background(),

		selectedUid: MagicUid,
		// default window height until account is drawn once
		scrollLen: 25,

		bodyCallbacks:  make(map[models.UID][]func(*types.FullMessage)),
		pendingBodies:  make(map[models.UID]any),
		pendingHeaders: make(map[models.UID]any),
		worker:         worker,

		needsFlags:      []models.UID{},
		fetchFlagsDelay: 50 * time.Millisecond,

		triggerNewEmail:        triggerNewEmail,
		triggerDirectoryChange: triggerDirectoryChange,
		triggerMailDeleted:     triggerMailDeleted,
		triggerMailAdded:       triggerMailAdded,
		triggerTagModified:     triggerTagModified,
		triggerFlagChanged:     triggerFlagChanged,

		onSelect: onSelect,
	}
}

func (store *MessageStore) Configure(
	defaultSort []*types.SortCriterion,
) {
	uiConf := store.ui()

	store.buildThreads = uiConf.ForceClientThreads ||
		!store.worker.Backend.Capabilities().Thread
	store.iterFactory = iterator.NewFactory(uiConf.ReverseOrder)

	// The following config values can be toggled by the user;
	// reset to default values when reloading config
	store.threadedView = uiConf.ThreadingEnabled
	store.threadContext = uiConf.ThreadContext

	// update the default sort criteria
	store.sortDefault = defaultSort
	if store.sortCriteria == nil {
		store.sortCriteria = defaultSort
	}
}

func (store *MessageStore) SetContext(ctx context.Context) {
	store.ctx = ctx
}

func (store *MessageStore) UpdateScroll(offset, length int) {
	store.scrollOffset = offset
	store.scrollLen = length
}

func (store *MessageStore) FetchHeaders(uids []models.UID,
	cb func(types.WorkerMessage),
) {
	// TODO: this could be optimized by pre-allocating toFetch and trimming it
	// at the end. In practice we expect to get most messages back in one frame.
	var toFetch []models.UID
	for _, uid := range uids {
		if _, ok := store.pendingHeaders[uid]; !ok {
			toFetch = append(toFetch, uid)
			store.pendingHeaders[uid] = nil
		}
	}
	if len(toFetch) > 0 {
		store.worker.PostAction(&types.FetchMessageHeaders{
			Context: store.ctx,
			Uids:    toFetch,
		},
			func(msg types.WorkerMessage) {
				switch msg.(type) {
				case *types.Error, *types.Done, *types.Cancelled:
					for _, uid := range toFetch {
						delete(store.pendingHeaders, uid)
					}
				}
				if cb != nil {
					cb(msg)
				}
			})
	}
}

// LoadHeaders gets the headers of messages even if the list changes meanwhile.
func (store *MessageStore) LoadHeaders(uids []models.UID, cb func(types.WorkerMessage)) {
	store.worker.PostAction(&types.FetchMessageHeaders{
		Context: context.Background(),
		Uids:    uids,
	}, cb)
}

func (store *MessageStore) FetchFull(uids []models.UID, cb func(*types.FullMessage)) {
	// TODO: this could be optimized by pre-allocating toFetch and trimming it
	// at the end. In practice we expect to get most messages back in one frame.
	var toFetch []models.UID
	for _, uid := range uids {
		if _, ok := store.pendingBodies[uid]; !ok {
			toFetch = append(toFetch, uid)
			store.pendingBodies[uid] = nil
		}
		// Also when the body is already on its way for someone else.
		if cb != nil {
			store.bodyCallbacks[uid] = append(store.bodyCallbacks[uid], cb)
		}
	}
	if len(toFetch) > 0 {
		store.worker.PostAction(&types.FetchFullMessages{
			Uids: toFetch,
		}, func(msg types.WorkerMessage) {
			if _, ok := msg.(*types.Error); ok {
				for _, uid := range toFetch {
					delete(store.pendingBodies, uid)
					delete(store.bodyCallbacks, uid)
				}
			}
		})
	}
}

func (store *MessageStore) FetchBodyPart(uid models.UID, part []int, cb func(io.Reader)) {
	store.worker.PostAction(&types.FetchMessageBodyPart{
		Uid:  uid,
		Part: part,
	}, func(resp types.WorkerMessage) {
		msg, ok := resp.(*types.MessageBodyPart)
		if !ok {
			return
		}
		cb(msg.Part.Reader)
	})
}

func merge(to *models.MessageInfo, from *models.MessageInfo) {
	if from.BodyStructure != nil {
		to.BodyStructure = from.BodyStructure
	}
	if from.Envelope != nil {
		to.Envelope = from.Envelope
	}
	to.Flags = from.Flags
	to.Labels = from.Labels
	to.Error = from.Error
	if from.Size != 0 {
		to.Size = from.Size
	}
	var zero time.Time
	if from.InternalDate != zero {
		to.InternalDate = from.InternalDate
	}
}

func (store *MessageStore) Update(msg types.WorkerMessage) {
	var newUids []models.UID
	update := false
	updateThreads := false
	directoryChange := false
	directoryContentsWasLoaded := store.directoryContentsLoaded
	start := store.scrollOffset
	end := store.scrollOffset + store.scrollLen
	previous := store.Uids()

	switch msg := msg.(type) {
	case *types.OpenDirectory:
		store.replacing, store.opened = true, true
		store.Sort(store.sortCriteria, nil)
		update = true
	case *types.DirectoryContents:
		newMap := make(map[models.UID]*models.MessageInfo, len(msg.Uids))
		for i, uid := range msg.Uids {
			if msg, ok := store.Messages[uid]; ok {
				newMap[uid] = msg
			} else {
				newMap[uid] = nil
				directoryChange = true
				if i >= start && i < end {
					newUids = append(newUids, uid)
				}
			}
		}
		store.Messages = newMap
		store.settle()
		store.reported, store.reportedThreads = msg.Uids, nil
		store.keepRevision(msg.Revision, false)
		store.keepUnfiltered()
		store.uids = store.present(msg.Uids)
		if store.builder != nil {
			store.builder.ForgetDeleted()
		}
		if store.threadedView {
			// The pending callback restores a list position that only made
			// sense for the previous list.
			store.threadsMutex.Lock()
			store.threadCallback = nil
			store.threadsMutex.Unlock()
			store.runThreadBuilderNow()
		}
		store.directoryContentsLoaded = true
		store.listReplaced(previous)
	case *types.DirectoryThreaded:
		if msg.Partial && store.waitsForAll() {
			return
		}
		if store.builder == nil {
			store.builder = NewThreadBuilder(store.iterFactory,
				store.ui().ThreadingBySubject)
		}
		store.builder.ForgetDeleted()
		if !msg.Partial {
			store.settle()
		}
		// include the messages that are hidden in folded threads
		store.reported, store.reportedThreads = threadUids(msg.Threads), msg.Threads
		store.keepRevision(msg.Revision, msg.Partial)
		if !msg.Partial {
			store.keepUnfiltered()
		}
		store.showThreads()

		newMap := make(map[models.UID]*models.MessageInfo, len(store.reported))
		for _, uid := range store.reported {
			if msg, ok := store.Messages[uid]; ok {
				newMap[uid] = msg
			} else {
				newMap[uid] = nil
				directoryChange = true
			}
		}
		iter := store.UidsIterator()
		for i := 0; i < end && iter.Next(); i++ {
			uid := iter.Value().(models.UID)
			if i >= start && newMap[uid] == nil {
				newUids = append(newUids, uid)
			}
		}

		store.Messages = newMap
		update = true
		if !msg.Partial {
			store.directoryContentsLoaded = true
		}
		store.listReplaced(previous)
	case *types.MessageInfo:
		infoUpdated := msg.Info.Envelope != nil || msg.Info.Error != nil
		if existing, ok := store.Messages[msg.Info.Uid]; ok && existing != nil {
			merge(existing, msg.Info)
		} else if infoUpdated {
			store.Messages[msg.Info.Uid] = msg.Info
			if store.selectedUid == msg.Info.Uid {
				store.onSelect(msg.Info)
			}
		} else if msg.Unsolicited {
			// We received an unsolicited update for a message we don't have
			// in store; store that update as is to ensure we have the same
			// "Unseen status" as the server. It will be properly replaced
			// if/when we need to fetch the message.
			store.Messages[msg.Info.Uid] = msg.Info
		}
		if msg.NeedsFlags {
			store.Lock()
			store.needsFlags = append(store.needsFlags, msg.Info.Uid)
			store.Unlock()
			store.fetchFlags()
		}
		seen := msg.Info.Flags.Has(models.SeenFlag)
		recent := msg.Info.Flags.Has(models.RecentFlag)
		if !seen && recent && msg.Info.Envelope != nil {
			store.triggerNewEmail(msg.Info)
		}
		if _, ok := store.pendingHeaders[msg.Info.Uid]; infoUpdated && ok {
			delete(store.pendingHeaders, msg.Info.Uid)
		}
		if store.builder != nil {
			store.builder.Update(msg.Info)
		}
		update = true
		updateThreads = true
	case *types.FullMessage:
		if _, ok := store.pendingBodies[msg.Content.Uid]; ok {
			delete(store.pendingBodies, msg.Content.Uid)
			if cbs, ok := store.bodyCallbacks[msg.Content.Uid]; ok {
				for _, cb := range cbs {
					cb(msg)
				}
				delete(store.bodyCallbacks, msg.Content.Uid)
			}
		}
	case *types.MessagesDeleted:
		if len(store.uids) < len(msg.Uids) {
			update = true
			break
		}

		toDelete := make(map[models.UID]any)
		for _, uid := range msg.Uids {
			toDelete[uid] = nil
			delete(store.Messages, uid)
			delete(store.Deleted, uid)
		}
		uids := make([]models.UID, 0, len(store.uids)-len(msg.Uids))
		for _, uid := range store.uids {
			if _, deleted := toDelete[uid]; deleted {
				continue
			}
			uids = append(uids, uid)
		}
		store.uids = uids
		store.reported = slices.DeleteFunc(slices.Clone(store.reported),
			func(uid models.UID) bool {
				_, deleted := toDelete[uid]
				return deleted
			})
		if len(store.withheld) > 0 {
			// The threads that are not shown are unknown to the builder.
			for _, thread := range store.reportedThreads {
				_ = thread.Walk(func(t *types.Thread, _ int, _ error) error {
					if _, deleted := toDelete[t.Uid]; deleted {
						t.Deleted = true
					}
					return nil
				})
			}
		}
		if len(uids) == 0 {
			store.Select(MagicUid)
		}

		var newResults []models.UID
		for _, res := range store.results {
			if _, deleted := toDelete[res]; !deleted {
				newResults = append(newResults, res)
			}
		}
		store.setResults(newResults)

		for uid := range toDelete {
			thread, err := store.Thread(uid)
			if err != nil {
				continue
			}
			thread.Deleted = true
		}

		update = true
		updateThreads = true
	}

	if update {
		store.update(updateThreads)
	}

	if directoryContentsWasLoaded && directoryChange && store.triggerDirectoryChange != nil {
		store.triggerDirectoryChange()
	}

	if len(newUids) > 0 {
		store.FetchHeaders(newUids, nil)
		if directoryContentsWasLoaded && store.triggerDirectoryChange != nil {
			store.triggerDirectoryChange()
		}
	}
}

func threadUids(threads []*types.Thread) []models.UID {
	uids := make([]models.UID, 0, len(threads))
	for _, thread := range threads {
		_ = thread.Walk(func(t *types.Thread, _ int, _ error) error {
			uids = append(uids, t.Uid)
			return nil
		})
	}
	return uids
}

// listReplaced puts the cursor and the search results back on messages that
// exist after the whole message list was replaced. previous is the visible
// list before the update.
func (store *MessageStore) listReplaced(previous []models.UID) {
	if len(store.results) > 0 {
		store.setResults(slices.DeleteFunc(slices.Clone(store.results),
			func(uid models.UID) bool {
				_, ok := store.Messages[uid]
				return !ok
			}))
	}

	hint := store.cursorHint
	store.cursorHint = cursorKeep
	selected := store.selectedUid
	if selected == MagicUid {
		return
	}
	if hint == cursorFirst {
		store.Select(MagicUid)
		return
	}
	if uid, ok := store.visible(selected); ok {
		if uid != selected {
			store.Select(uid)
		}
		return
	}
	if hint == cursorKeep {
		position := slices.Index(previous, selected)
		iter := store.iterFactory.NewIterator(previous)
		step := 1
		if iter.StartIndex() > iter.EndIndex() {
			step = -1
		}
		if position >= 0 {
			for _, direction := range []int{step, -step} {
				for i := position + direction; i >= 0 && i < len(previous); i += direction {
					if uid, ok := store.visible(previous[i]); ok {
						store.Select(uid)
						return
					}
				}
			}
		}
	}
	store.Select(MagicUid)
}

// visible returns the UID of the row where a message is displayed: the message
// itself, or the head of the fold that hides it. It returns false if the
// message is not in the list.
func (store *MessageStore) visible(uid models.UID) (models.UID, bool) {
	if !store.listed(uid) {
		return MagicUid, false
	}
	if !store.threadedView {
		return uid, true
	}
	thread, err := store.Thread(uid)
	if err != nil {
		return uid, true
	}
	for thread.Hidden > 0 && thread.Parent != nil {
		thread = thread.Parent
	}
	return thread.Uid, true
}

// FirstOnUpdate moves the cursor to the first message when the list that is
// currently being fetched arrives.
func (store *MessageStore) FirstOnUpdate() {
	store.cursorHint = cursorFirst
}

func (store *MessageStore) OnUpdate(fn func(store *MessageStore)) {
	store.onUpdate = fn
}

func (store *MessageStore) OnUpdateDirs(fn func()) {
	store.onUpdateDirs = fn
}

func (store *MessageStore) update(threads bool) {
	if store.onUpdate != nil {
		store.onUpdate(store)
	}
	if store.onUpdateDirs != nil {
		store.onUpdateDirs()
	}
	if store.ThreadedView() && threads {
		switch {
		case store.BuildThreads():
			store.runThreadBuilder()
		default:
			if store.builder == nil {
				store.builder = NewThreadBuilder(store.iterFactory,
					store.ui().ThreadingBySubject)
			}
			store.threadsMutex.Lock()
			store.builder.RebuildUids(store.threads,
				store.ReverseThreadOrder())
			store.threadsMutex.Unlock()
		}
	}
}

func (store *MessageStore) ReverseThreadOrder() bool {
	return store.ui().ReverseThreadOrder
}

func (store *MessageStore) SetThreadedView(thread bool) {
	store.threadedView = thread
	if store.buildThreads {
		if store.threadedView {
			store.runThreadBuilder()
		} else if store.threadBuilderDebounce != nil {
			store.threadBuilderDebounce.Stop()
		}
		return
	}
	store.Sort(store.sortCriteria, nil)
}

func (store *MessageStore) ThreadsIterator() iterator.Iterator {
	store.threadsMutex.Lock()
	defer store.threadsMutex.Unlock()
	return store.iterFactory.NewIterator(store.threads)
}

func (store *MessageStore) ThreadedView() bool {
	return store.threadedView
}

func (store *MessageStore) ToggleThreadContext() {
	if !store.threadedView {
		return
	}
	store.threadContext = !store.threadContext
	store.Sort(store.sortCriteria, nil)
}

func (store *MessageStore) BuildThreads() bool {
	return store.buildThreads
}

func (store *MessageStore) runThreadBuilder() {
	if store.builder == nil {
		store.builder = NewThreadBuilder(store.iterFactory,
			store.ui().ThreadingBySubject)
		for _, msg := range store.Messages {
			store.builder.Update(msg)
		}
	}
	if store.threadBuilderDebounce != nil {
		store.threadBuilderDebounce.Stop()
	}
	store.threadBuilderDebounce = time.AfterFunc(store.ui().ClientThreadsDelay,
		func() {
			store.runThreadBuilderNow()
			ui.Invalidate()
		},
	)
}

// runThreadBuilderNow runs the threadbuilder without any debounce logic
func (store *MessageStore) runThreadBuilderNow() {
	if store.builder == nil {
		store.builder = NewThreadBuilder(store.iterFactory,
			store.ui().ThreadingBySubject)
		for _, msg := range store.Messages {
			store.builder.Update(msg)
		}
	}
	// build new threads
	th := store.builder.Threads(store.uids, store.ReverseThreadOrder(),
		store.ui().SortThreadSiblings)

	// save local threads to the message store variable and
	// run callback if defined (callback should reposition cursor)
	store.threadsMutex.Lock()
	store.threads = th
	if store.threadCallback != nil {
		store.threadCallback()
	}
	store.threadsMutex.Unlock()

	// invalidate message list
	if store.onUpdate != nil {
		store.onUpdate(store)
	}
}

// Thread returns the thread for the given UId
func (store *MessageStore) Thread(uid models.UID) (*types.Thread, error) {
	if store.builder == nil {
		return nil, errors.New("no threads found")
	}
	return store.builder.ThreadForUid(uid)
}

// SelectedThread returns the thread with the UID from the selected message
func (store *MessageStore) SelectedThread() (*types.Thread, error) {
	return store.Thread(store.SelectedUid())
}

func (store *MessageStore) Fold(uid models.UID, toggle bool) error {
	return store.doThreadFolding(uid, true, toggle)
}

func (store *MessageStore) Unfold(uid models.UID, toggle bool) error {
	return store.doThreadFolding(uid, false, toggle)
}

func (store *MessageStore) doThreadFolding(uid models.UID, hide bool, toggle bool) error {
	thread, err := store.Thread(uid)
	if err != nil {
		return err
	}
	if thread.FirstChild == nil && thread.Parent != nil && (hide || toggle) {
		// nothing below the last reply: fold the conversation it is in
		thread = thread.Root()
		uid = thread.Uid
	}
	if thread.FirstChild == nil {
		return nil
	}
	if err = foldThread(thread, hide, toggle); err != nil {
		return err
	}
	if store.builder == nil {
		return errors.New("No thread builder available")
	}
	store.Select(uid)
	store.rebuildUids()
	return nil
}

// FoldAll folds or unfolds all threads at once.
func (store *MessageStore) FoldAll(hide bool, toggle bool) error {
	if store.builder == nil {
		return errors.New("No thread builder available")
	}
	store.threadsMutex.Lock()
	for _, thread := range store.threads {
		if thread.FirstChild == nil {
			continue
		}
		if err := foldThread(thread, hide, toggle); err != nil {
			store.threadsMutex.Unlock()
			return err
		}
	}
	store.threadsMutex.Unlock()
	if uid, ok := store.visible(store.SelectedUid()); ok {
		store.Select(uid)
	}
	store.rebuildUids()
	return nil
}

func (store *MessageStore) rebuildUids() {
	store.threadsMutex.Lock()
	defer store.threadsMutex.Unlock()
	store.builder.RebuildUids(store.threads, store.ReverseThreadOrder())
}

func foldThread(thread *types.Thread, hide bool, toggle bool) error {
	uid := thread.Uid
	folded := thread.FirstChild.Hidden > 0
	if !toggle && hide && folded {
		return nil
	}
	return thread.Walk(func(t *types.Thread, _ int, __ error) error {
		if t.Uid != uid {
			switch {
			case toggle:
				if folded {
					if t.Hidden > 1 {
						t.Hidden--
					} else {
						t.Hidden = 0
					}
				} else {
					t.Hidden++
				}
			case hide:
				t.Hidden++
			case t.Hidden > 1:
				t.Hidden--
			default:
				t.Hidden = 0
			}
		}
		return nil
	})
}

func (store *MessageStore) Delete(uids []models.UID, mfs *types.MultiFileStrategy,
	cb func(msg types.WorkerMessage),
) {
	for _, uid := range uids {
		store.Deleted[uid] = nil
	}

	store.worker.PostAction(&types.DeleteMessages{Uids: uids, MultiFileStrategy: mfs},
		func(msg types.WorkerMessage) {
			if _, ok := msg.(*types.Error); ok {
				store.revertDeleted(uids)
			}
			if _, ok := msg.(*types.Unsupported); ok {
				store.revertDeleted(uids)
			}
			if _, ok := msg.(*types.Done); ok {
				store.triggerMailDeleted()
			}
			cb(msg)
		})
}

// Conversation returns the UIDs of all known messages in the thread of uid.
func (store *MessageStore) Conversation(uid models.UID) []models.UID {
	thread, err := store.Thread(uid)
	if err != nil || thread == nil {
		return []models.UID{uid}
	}
	for thread.Parent != nil {
		thread = thread.Parent
	}
	var uids []models.UID
	_ = thread.Walk(func(t *types.Thread, _ int, _ error) error {
		if _, known := store.Messages[t.Uid]; known {
			uids = append(uids, t.Uid)
		}
		return nil
	})
	if !slices.Contains(uids, uid) {
		uids = append(uids, uid)
	}
	return uids
}

// waitsForAll tells to ignore an incomplete list: do not shrink the one that is
// on screen for a moment, the cursor could be anywhere in it.
func (store *MessageStore) waitsForAll() bool {
	return len(store.uids) > 0 && store.cursorHint == cursorKeep
}

func (store *MessageStore) keepUnfiltered() {
	if store.fetchFilter == nil {
		store.unfiltered = store.reported
	}
}

func (store *MessageStore) keepRevision(revision string, partial bool) {
	if store.since == "" || store.opened && store.fetchFilter == nil {
		store.since = revision
		store.opened = store.opened && partial
	}
}

// Listing tells which mail is not a surprise to the user: the messages in Uids,
// those in Hidden that he saw before he set a filter, and others that were there when he opened the folder, at Revision. Mail that
// arrived later and is not in Uids does not match the folder or the filter, and
// nothing told him about it.
type Listing struct {
	Uids     []models.UID
	Hidden   []models.UID
	Revision string
}

func (store *MessageStore) listing() Listing {
	listing := Listing{Uids: store.reported, Revision: store.since}
	if store.filter != nil {
		listing.Hidden = store.unfiltered
	}
	return listing
}

// Drawn records that the list as it is now was on screen.
func (store *MessageStore) Drawn() {
	listing := store.listing()
	store.drawn = &listing
}

// Listed returns the list that was last on screen. The current one may contain
// mail that arrived behind an open message.
func (store *MessageStore) Listed() Listing {
	if store.drawn != nil {
		return *store.drawn
	}
	listing := store.listing()
	if len(listing.Uids) > 0 || listing.Revision != "" {
		store.drawn = &listing // a message was opened without the list
	}
	return listing
}

// Changing tells that the row under the cursor is not the one the user asked
// for: another folder, filter or search result is on its way.
func (store *MessageStore) Changing() bool {
	return store.replacing || store.searching > 0
}

// Withhold takes messages out of the list while an action on them is pending.
// The cursor moves to the next message that stays. Release brings them back.
func (store *MessageStore) Withhold(uids []models.UID) {
	if store.withheld == nil {
		store.withheld = make(map[models.UID]any)
	}
	for _, uid := range uids {
		store.withheld[uid] = nil
	}
	if _, hidden := store.withheld[store.SelectedUid()]; hidden {
		// The first row below the cursor that stays, else the last above.
		next, below := MagicUid, false
		for rows := store.UidsIterator(); rows.Next(); {
			uid := rows.Value().(models.UID)
			if uid == store.selectedUid {
				below = true
			} else if _, hidden := store.withheld[uid]; !hidden {
				next = uid
				if below {
					break
				}
			}
		}
		store.Select(next)
	}
	store.showPresent()
}

// Release shows withheld messages again, unless they left the folder.
func (store *MessageStore) Release(uids []models.UID) {
	for _, uid := range uids {
		delete(store.withheld, uid)
	}
	store.showPresent()
}

// Settle releases messages at the next refresh of the folder.
func (store *MessageStore) Settle(uids []models.UID) {
	if store.settled == nil {
		store.settled = make(map[models.UID]any)
	}
	for _, uid := range uids {
		store.settled[uid] = nil
	}
}

func (store *MessageStore) present(uids []models.UID) []models.UID {
	if len(store.withheld) == 0 {
		return uids
	}
	shown := make([]models.UID, 0, len(uids))
	for _, uid := range uids {
		if _, hidden := store.withheld[uid]; !hidden {
			shown = append(shown, uid)
		}
	}
	return shown
}

// listed tells whether a message is in the list, possibly folded away.
func (store *MessageStore) listed(uid models.UID) bool {
	_, known := store.Messages[uid]
	_, hidden := store.withheld[uid]
	return known && !hidden
}

// settle ends the wait for a refresh, see Settle.
func (store *MessageStore) settle() {
	for uid := range store.settled {
		delete(store.withheld, uid)
	}
	store.settled = nil
}

// showThreads displays the threads of the backend. One is left out when all of
// its messages are withheld: mail that arrives meanwhile shows its thread.
func (store *MessageStore) showThreads() {
	threads := store.reportedThreads
	if len(store.withheld) > 0 {
		threads = make([]*types.Thread, 0, len(store.reportedThreads))
		for _, thread := range store.reportedThreads {
			if len(store.present(threadUids([]*types.Thread{thread}))) > 0 {
				threads = append(threads, thread)
			}
		}
	}
	store.threadsMutex.Lock()
	defer store.threadsMutex.Unlock()
	store.threads = threads
	store.uids = threadUids(threads)
	store.builder.RebuildUids(threads, store.ReverseThreadOrder())
}

func (store *MessageStore) showPresent() {
	if store.reportedThreads != nil && store.builder != nil {
		store.showThreads()
		if store.onUpdate != nil {
			store.onUpdate(store)
		}
		ui.Invalidate()
		return
	}
	shown := store.present(store.reported)
	if slices.Equal(shown, store.uids) {
		return
	}
	store.uids = shown
	if store.ThreadedView() {
		store.runThreadBuilderNow()
	} else if store.onUpdate != nil {
		store.onUpdate(store)
	}
	ui.Invalidate()
}

func (store *MessageStore) revertDeleted(uids []models.UID) {
	for _, uid := range uids {
		delete(store.Deleted, uid)
	}
}

func (store *MessageStore) Copy(uids []models.UID, dest string, createDest bool,
	mfs *types.MultiFileStrategy, cb func(msg types.WorkerMessage),
) {
	if createDest {
		store.worker.PostAction(&types.CreateDirectory{
			Directory: dest,
			Quiet:     true,
		}, cb)
	}

	store.worker.PostAction(&types.CopyMessages{
		Destination:       dest,
		Uids:              uids,
		MultiFileStrategy: mfs,
	}, func(msg types.WorkerMessage) {
		if _, ok := msg.(*types.Done); ok {
			store.triggerMailAdded(dest)
		}
		cb(msg)
	})
}

func (store *MessageStore) Move(uids []models.UID, dest string, createDest bool,
	mfs *types.MultiFileStrategy, cb func(msg types.WorkerMessage),
) {
	for _, uid := range uids {
		store.Deleted[uid] = nil
	}

	if createDest {
		store.worker.PostAction(&types.CreateDirectory{
			Directory: dest,
			Quiet:     true,
		}, nil) // quiet doesn't return an error, don't want the done cb here
	}

	store.worker.PostAction(&types.MoveMessages{
		Destination:       dest,
		Uids:              uids,
		MultiFileStrategy: mfs,
	}, func(msg types.WorkerMessage) {
		switch msg.(type) {
		case *types.Error:
			store.revertDeleted(uids)
			cb(msg)
		case *types.Done:
			store.triggerMailDeleted()
			store.triggerMailAdded(dest)
			cb(msg)
		}
	})
}

func (store *MessageStore) Append(dest string, flags models.Flags, date time.Time,
	reader io.Reader, length int, cb func(msg types.WorkerMessage),
) {
	store.worker.PostAction(&types.CreateDirectory{
		Directory: dest,
		Quiet:     true,
	}, nil)

	store.worker.PostAction(&types.AppendMessage{
		Destination: dest,
		Flags:       flags,
		Date:        date,
		Reader:      reader,
		Length:      length,
	}, func(msg types.WorkerMessage) {
		if _, ok := msg.(*types.Done); ok {
			store.triggerMailAdded(dest)
		}
		cb(msg)
	})
}

func (store *MessageStore) Flag(uids []models.UID, flags models.Flags,
	enable bool, cb func(msg types.WorkerMessage),
) {
	store.worker.PostAction(&types.FlagMessages{
		Enable: enable,
		Flags:  flags,
		Uids:   uids,
	}, func(msg types.WorkerMessage) {
		var flagName string
		switch flags {
		case models.SeenFlag:
			flagName = "seen"
		case models.AnsweredFlag:
			flagName = "answered"
		case models.ForwardedFlag:
			flagName = "forwarded"
		case models.FlaggedFlag:
			flagName = "flagged"
		case models.DraftFlag:
			flagName = "draft"
		}
		if _, ok := msg.(*types.Done); ok {
			store.triggerFlagChanged(flagName)
		}
		if cb != nil {
			cb(msg)
		}
	})
}

func (store *MessageStore) Answered(uids []models.UID, answered bool,
	cb func(msg types.WorkerMessage),
) {
	store.worker.PostAction(&types.AnsweredMessages{
		Answered: answered,
		Uids:     uids,
	}, cb)
}

func (store *MessageStore) Forwarded(uids []models.UID, forwarded bool,
	cb func(msg types.WorkerMessage),
) {
	store.worker.PostAction(&types.ForwardedMessages{
		Forwarded: forwarded,
		Uids:      uids,
	}, cb)
}

func (store *MessageStore) Uids() []models.UID {
	if store.ThreadedView() && store.builder != nil {
		if uids := store.builder.Uids(); len(uids) > 0 {
			return uids
		}
	}
	return store.uids
}

func (store *MessageStore) UidsIterator() iterator.Iterator {
	return store.iterFactory.NewIterator(store.Uids())
}

func (store *MessageStore) Selected() *models.MessageInfo {
	return store.Messages[store.selectedUid]
}

func (store *MessageStore) SelectedUid() models.UID {
	if store.selectedUid == MagicUid && len(store.Uids()) > 0 {
		iter := store.UidsIterator()
		idx := iter.StartIndex()
		if store.ui().SelectLast {
			idx = iter.EndIndex()
		}
		store.Select(store.Uids()[idx])
	}
	return store.selectedUid
}

func (store *MessageStore) Select(uid models.UID) {
	store.selectPriv(uid, false)
	if store.onSelect != nil {
		store.onSelect(store.Selected())
	}
}

func (store *MessageStore) selectPriv(uid models.UID, lockHeld bool) {
	if !lockHeld {
		store.threadsMutex.Lock()
	}
	if store.threadCallback != nil {
		store.threadCallback = nil
	}
	if !lockHeld {
		store.threadsMutex.Unlock()
	}
	store.selectedUid = uid
	if store.marker != nil {
		store.marker.UpdateVisualMark()
	}
}

func (store *MessageStore) NextPrev(delta int) {
	uids := store.Uids()
	if len(uids) == 0 {
		return
	}

	iter := store.iterFactory.NewIterator(uids)

	newIdx := store.FindIndexByUid(store.SelectedUid())
	if newIdx < 0 {
		store.Select(uids[iter.StartIndex()])
		return
	}
	newIdx = iterator.MoveIndex(
		newIdx,
		delta,
		iter,
		iterator.FixBounds,
	)
	store.Select(uids[newIdx])

	if store.BuildThreads() && store.ThreadedView() {
		store.threadsMutex.Lock()
		store.threadCallback = func() {
			if uids := store.Uids(); len(uids) > newIdx {
				store.selectPriv(uids[newIdx], true)
			}
		}
		store.threadsMutex.Unlock()
	}

	if store.marker != nil {
		store.marker.UpdateVisualMark()
	}
	store.updateResults()
}

// AlignCursor moves the cursor to the message that is open in a viewer, so that
// next and previous are relative to what the user reads. The two differ after
// the list changed, or when several messages are open. It returns the number of
// messages left to move out of delta.
func (store *MessageStore) AlignCursor(open *models.MessageInfo, delta int) int {
	if open == nil || open.Uid == store.SelectedUid() {
		return delta
	}
	if store.FindIndexByUid(open.Uid) >= 0 {
		store.Select(open.Uid)
	} else if delta > 0 {
		// The message left the list. The cursor is on the one that followed.
		delta--
	}
	return delta
}

func (store *MessageStore) Next() {
	store.NextPrev(1)
}

func (store *MessageStore) Prev() {
	store.NextPrev(-1)
}

func (store *MessageStore) Search(terms *types.SearchCriteria,
	cb func([]models.UID), failed func(),
) {
	store.searching++
	store.worker.PostAction(&types.SearchDirectory{
		Context:  store.ctx,
		Criteria: terms,
	}, func(msg types.WorkerMessage) {
		switch msg.(type) {
		case *types.SearchResults, *types.Error, *types.Cancelled, *types.Unsupported:
			store.searching = max(store.searching-1, 0)
		}
		if _, ok := msg.(*types.Error); ok {
			failed()
		}
		if msg, ok := msg.(*types.SearchResults); ok {
			// Messages in folded threads are part of the list too.
			uids := make([]models.UID, 0, len(msg.Uids))
			for _, uid := range msg.Uids {
				if store.listed(uid) {
					uids = append(uids, uid)
				}
			}
			order := store.uids
			if store.threadedView && store.builder != nil {
				store.threadsMutex.Lock()
				order = store.builder.orderUids(store.threads,
					store.ReverseThreadOrder(),
					func(*types.Thread) bool { return true })
				store.threadsMutex.Unlock()
			}
			sort.SortBy(uids, order)
			cb(uids)
		}
	})
}

func (store *MessageStore) ApplySearch(results []models.UID) {
	store.setResults(results)
	store.resultIndex = -1
	store.NextResult()
}

// IsResult returns true if uid is a search result
func (store *MessageStore) IsResult(uid models.UID) bool {
	_, ok := store.resultSet[uid]
	return ok
}

func (store *MessageStore) setResults(results []models.UID) {
	store.results = results
	store.resultSet = make(map[models.UID]struct{}, len(results))
	for _, uid := range results {
		store.resultSet[uid] = struct{}{}
	}
}

// SetFilter adds terms to the current filter. The returned function restores
// the previous filter.
func (store *MessageStore) SetFilter(terms *types.SearchCriteria) func() {
	previous := store.filter
	store.filter = previous.Combine(terms)
	store.cursorHint = cursorKeepOrFirst
	return func() {
		store.filter = previous
		store.cursorHint = cursorKeep
	}
}

// ResetFilter drops the filter, the search results and the sort order without
// fetching the list again.
func (store *MessageStore) ResetFilter() {
	store.filter = nil
	store.setResults(nil)
	store.sortCriteria = store.sortDefault
}

// ResetList drops the message list. It is used when the query behind the list
// changes and none of the old messages are expected to be in the new one.
func (store *MessageStore) ResetList() {
	store.ResetFilter()
	store.threadsMutex.Lock()
	store.threads = nil
	store.threadCallback = nil
	store.threadsMutex.Unlock()
	store.uids = nil
	store.reported, store.reportedThreads = nil, nil
	store.unfiltered, store.drawn, store.since = nil, nil, ""
	store.builder = nil
	store.Messages = make(map[models.UID]*models.MessageInfo)
	store.directoryContentsLoaded = false
	store.Select(MagicUid)
}

func (store *MessageStore) ApplyClear() {
	store.ResetFilter()
	store.Sort(store.sortDefault, nil)
}

func (store *MessageStore) updateResults() {
	if len(store.results) == 0 || store.resultIndex < 0 {
		return
	}
	uid := store.SelectedUid()
	for i, u := range store.results {
		if uid == u {
			store.resultIndex = i
			break
		}
	}
}

func (store *MessageStore) nextPrevResult(delta int) {
	if len(store.results) == 0 {
		return
	}
	iter := store.iterFactory.NewIterator(store.results)
	if store.resultIndex < 0 {
		store.resultIndex = iter.StartIndex()
	} else {
		store.resultIndex = iterator.MoveIndex(
			store.resultIndex,
			delta,
			iter,
			iterator.WrapBounds,
		)
	}
	store.reveal(store.results[store.resultIndex])
	store.Select(store.results[store.resultIndex])
	store.update(false)
}

// reveal unfolds the thread that hides a message.
func (store *MessageStore) reveal(uid models.UID) {
	if !store.threadedView {
		return
	}
	thread, err := store.Thread(uid)
	if err != nil || thread.Hidden == 0 {
		return
	}
	_ = thread.Root().Walk(func(t *types.Thread, _ int, _ error) error {
		t.Hidden = 0
		return nil
	})
	store.rebuildUids()
}

func (store *MessageStore) NextResult() {
	store.nextPrevResult(1)
}

func (store *MessageStore) PrevResult() {
	store.nextPrevResult(-1)
}

func (store *MessageStore) ModifyLabels(uids []models.UID, add, remove, toggle []string,
	cb func(msg types.WorkerMessage),
) {
	store.worker.PostAction(&types.ModifyLabels{
		Uids:   uids,
		Add:    add,
		Remove: remove,
		Toggle: toggle,
	}, func(msg types.WorkerMessage) {
		if _, ok := msg.(*types.Done); ok {
			store.triggerTagModified(add, remove, toggle)
		}
		cb(msg)
	})
}

func (store *MessageStore) Sort(criteria []*types.SortCriterion, cb func(types.WorkerMessage)) {
	store.sortCriteria = criteria
	store.Sorting = true
	store.sortSeq++
	seq := store.sortSeq

	if store.fetchFilter != store.filter {
		store.replacing = true
	}
	if store.cancelFetch != nil && store.fetchFilter != store.filter {
		// do not wait for a list that nobody wants to see anymore
		store.cancelFetch()
	}
	ctx, cancel := context.WithCancel(store.ctx)
	store.cancelFetch = cancel
	store.fetchFilter = store.filter

	handle_return := func(msg types.WorkerMessage) {
		switch msg := msg.(type) {
		case *types.DirectoryThreaded:
			if seq == store.sortSeq && !(msg.Partial && store.waitsForAll()) {
				store.replacing = false
			}
		case *types.Done, *types.Error, *types.Cancelled, *types.Unsupported:
			// a newer request may still be running
			if seq == store.sortSeq {
				store.Sorting = false
				store.replacing = false
			}
			store.Select(store.SelectedUid())
		}
		if cb != nil {
			cb(msg)
		}
	}

	if store.threadedView && !store.buildThreads {
		store.worker.PostAction(&types.FetchDirectoryThreaded{
			Context:       ctx,
			SortCriteria:  criteria,
			Filter:        store.filter,
			ThreadContext: store.threadContext,
		}, handle_return)
	} else {
		store.worker.PostAction(&types.FetchDirectoryContents{
			Context:      ctx,
			SortCriteria: criteria,
			Filter:       store.filter,
		}, handle_return)
	}
}

func (store *MessageStore) GetCurrentSortCriteria() []*types.SortCriterion {
	return store.sortCriteria
}

func (store *MessageStore) SetMarker(m marker.Marker) {
	store.marker = m
}

func (store *MessageStore) Marker() marker.Marker {
	if store.marker == nil {
		store.marker = marker.New(store)
	}
	return store.marker
}

// FindIndexByUid returns the index in store.Uids() or -1 if not found
func (store *MessageStore) FindIndexByUid(uid models.UID) int {
	for idx, u := range store.Uids() {
		if u == uid {
			return idx
		}
	}
	return -1
}

// Capabilities returns a models.Capabilities struct or nil if not available
func (store *MessageStore) Capabilities() *models.Capabilities {
	return store.worker.Backend.Capabilities()
}

// SelectedIndex returns the index of the selected message in the uid list or
// -1 if not found
func (store *MessageStore) SelectedIndex() int {
	return store.FindIndexByUid(store.selectedUid)
}

func (store *MessageStore) fetchFlags() {
	if store.fetchFlagsDebounce != nil {
		store.fetchFlagsDebounce.Stop()
	}
	store.fetchFlagsDebounce = time.AfterFunc(store.fetchFlagsDelay, func() {
		store.Lock()
		store.worker.PostAction(&types.FetchMessageFlags{
			Context: store.ctx,
			Uids:    store.needsFlags,
		}, nil)
		store.needsFlags = []models.UID{}
		store.Unlock()
	})
}
