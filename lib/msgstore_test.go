package lib

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
	"github.com/emersion/go-message/mail"
)

type threadBackend struct{}

func (threadBackend) Run()                  {}
func (threadBackend) PathSeparator() string { return "/" }
func (threadBackend) Capabilities() *models.Capabilities {
	return &models.Capabilities{Sort: true, Thread: true}
}

// testStore is a store on a worker whose replies are given by the test.
func testStore(t *testing.T, conf config.UIConfig) *MessageStore {
	t.Helper()
	worker := types.NewWorker("test")
	worker.Backend = threadBackend{}
	store := NewMessageStore(worker, "INBOX",
		func() *config.UIConfig { return &conf },
		nil, nil, nil, nil, nil, nil, func(*models.MessageInfo) {})
	store.Configure(nil)
	return store
}

func conversation(uids ...models.UID) *types.Thread {
	root := &types.Thread{Uid: uids[0]}
	parent := root
	for _, uid := range uids[1:] {
		child := &types.Thread{Uid: uid}
		parent.AddChild(child)
		parent = child
	}
	return root
}

// threaded is a reply with threads from the top to the bottom of the list. The
// worker sends them the other way around.
func threaded(threads ...*types.Thread) *types.DirectoryThreaded {
	slices.Reverse(threads)
	return &types.DirectoryThreaded{Threads: threads}
}

func action(t *testing.T, store *MessageStore) types.WorkerMessage {
	t.Helper()
	for {
		select {
		case msg := <-store.worker.Actions():
			if _, ok := msg.(*types.FetchMessageHeaders); ok {
				continue
			}
			return msg
		case <-time.After(time.Second):
			t.Fatal("no request was sent to the worker")
		}
	}
}

func checkSelected(t *testing.T, store *MessageStore, want models.UID) {
	t.Helper()
	if got := store.SelectedUid(); got != want {
		t.Fatalf("cursor is on %q, want %q", got, want)
	}
}

func checkUids(t *testing.T, store *MessageStore, want ...models.UID) {
	t.Helper()
	var got []models.UID
	for iter := store.UidsIterator(); iter.Next(); {
		got = append(got, iter.Value().(models.UID))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("list shows %q, want %q", got, want)
	}
}

func TestCursorGoesToNeighbourWhenMessageLeaves(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(threaded(conversation("a"), conversation("b"),
		conversation("c"), conversation("d")))
	store.Select("b")
	store.Update(threaded(conversation("a"), conversation("c"), conversation("d")))
	checkSelected(t, store, "c")
	// b and the last message leave: only the one above is left
	store.Select("d")
	store.Update(threaded(conversation("a"), conversation("c")))
	checkSelected(t, store, "c")
}

func TestCursorStaysOnMessageWhenListChangesAfterMove(t *testing.T) {
	store := testStore(t, config.UIConfig{
		ThreadingEnabled: true, ForceClientThreads: true,
		ClientThreadsDelay: time.Hour,
	})
	store.Update(&types.DirectoryContents{Uids: []models.UID{"d", "c", "b", "a"}})
	for _, uid := range []models.UID{"a", "b", "c", "d"} {
		store.Update(&types.MessageInfo{Info: &models.MessageInfo{
			Uid: uid, Flags: models.SeenFlag, RFC822Headers: &mail.Header{},
			Envelope: &models.Envelope{MessageId: string(uid)},
		}})
	}
	store.runThreadBuilderNow()
	store.Select("b")
	store.NextPrev(1)
	checkSelected(t, store, "c")
	// an older message leaves right after the key press
	store.Update(&types.DirectoryContents{Uids: []models.UID{"c", "b", "a"}})
	checkSelected(t, store, "c")
}

func TestNextIsRelativeToOpenMessage(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(threaded(conversation("a"), conversation("b"),
		conversation("c"), conversation("d")))

	// another message was selected since b was opened
	store.Select("d")
	store.NextPrev(store.AlignCursor(&models.MessageInfo{Uid: "b"}, 1))
	checkSelected(t, store, "c")

	// the open message left the folder, c must not be skipped
	store.Select("b")
	store.Update(threaded(conversation("a"), conversation("c"), conversation("d")))
	store.NextPrev(store.AlignCursor(&models.MessageInfo{Uid: "b"}, 1))
	checkSelected(t, store, "c")
	store.Select("c")
	store.NextPrev(store.AlignCursor(&models.MessageInfo{Uid: "b"}, -1))
	checkSelected(t, store, "a")
}

func TestFoldAll(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(threaded(conversation("a", "a1", "a2"), conversation("b"),
		conversation("c", "c1")))
	store.Select("a2")
	if err := store.FoldAll(true, false); err != nil {
		t.Fatal(err)
	}
	checkUids(t, store, "a", "b", "c")
	checkSelected(t, store, "a")
	if err := store.FoldAll(false, false); err != nil {
		t.Fatal(err)
	}
	checkUids(t, store, "a", "a1", "a2", "b", "c", "c1")
}

func TestFoldOnLastReplyFoldsConversation(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(threaded(conversation("a", "a1", "a2"), conversation("b")))
	store.Select("a2")
	if err := store.Fold("a2", false); err != nil {
		t.Fatal(err)
	}
	checkUids(t, store, "a", "b")
	checkSelected(t, store, "a")
}

func TestFilterShowsReplyOfFoldedThread(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(threaded(conversation("a", "a1"), conversation("b")))
	if err := store.Fold("a", false); err != nil {
		t.Fatal(err)
	}
	// only the reply matches the filter
	store.Update(threaded(conversation("a1"), conversation("b")))
	checkUids(t, store, "a1", "b")
}

func TestMessageComesBackAfterRemoval(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(threaded(conversation("a"), conversation("b")))
	store.Update(&types.MessagesDeleted{Uids: []models.UID{"b"}})
	checkUids(t, store, "a")
	store.Update(threaded(conversation("a"), conversation("b")))
	checkUids(t, store, "a", "b")
}

func TestSearchFindsMessagesInFoldedThreads(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(threaded(conversation("a", "a1", "a2"), conversation("b"),
		conversation("c", "c1")))
	if err := store.FoldAll(true, false); err != nil {
		t.Fatal(err)
	}
	store.Search(&types.SearchCriteria{}, store.ApplySearch, nil)
	store.worker.ProcessMessage(&types.SearchResults{
		Message: types.RespondTo(action(t, store)),
		// "x" matches but is not in the current list
		Uids: []models.UID{"a1", "x", "c1", "a2"},
	})
	checkSelected(t, store, "a1")
	checkUids(t, store, "a", "a1", "a2", "b", "c")
	store.NextResult()
	checkSelected(t, store, "a2")
	store.NextResult()
	checkSelected(t, store, "c1")
	checkUids(t, store, "a", "a1", "a2", "b", "c", "c1")
	store.PrevResult()
	checkSelected(t, store, "a2")

	// a result that leaves the list is not a result anymore
	store.Update(threaded(conversation("a", "a1"), conversation("b")))
	store.Select("b")
	store.NextResult()
	checkSelected(t, store, "a1")
}

func TestFailedFilterIsUndone(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(threaded(conversation("a"), conversation("b")))
	store.SetFilter(&types.SearchCriteria{Terms: []string{"good"}})
	undo := store.SetFilter(&types.SearchCriteria{Terms: []string{"date:foo("}})
	undo()
	store.SetFilter(&types.SearchCriteria{Terms: []string{"next"}})
	store.Sort(nil, nil)
	fetch := action(t, store).(*types.FetchDirectoryThreaded)
	if got := fetch.Filter.Terms; !reflect.DeepEqual(got, []string{"good", "next"}) {
		t.Fatalf("filter terms = %q", got)
	}
}

func TestOldReplyDoesNotEndLoading(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.SetContext(context.Background())
	store.Sort(nil, nil)
	first := action(t, store)
	store.Sort(nil, nil)
	second := action(t, store)
	store.worker.ProcessMessage(&types.Cancelled{Message: types.RespondTo(first)})
	if !store.Sorting {
		t.Fatal("the list looks complete while the newest request is running")
	}
	store.worker.ProcessMessage(&types.Done{Message: types.RespondTo(second)})
	if store.Sorting {
		t.Fatal("the list still looks incomplete")
	}
}

func TestPartialListNeverInterruptsReading(t *testing.T) {
	partial := func() *types.DirectoryThreaded {
		msg := threaded(conversation("a"), conversation("b"))
		msg.Partial = true
		return msg
	}
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Update(partial())
	checkUids(t, store, "a", "b")
	store.Select("b")
	store.Update(threaded(conversation("a"), conversation("b"),
		conversation("c"), conversation("d")))
	checkSelected(t, store, "b")

	// a refresh while the cursor is further down
	store.Select("d")
	store.Update(partial())
	checkUids(t, store, "a", "b", "c", "d")
	checkSelected(t, store, "d")

	// a filter shows the first matches at once
	store.SetFilter(&types.SearchCriteria{})
	store.Update(partial())
	checkUids(t, store, "a", "b")
	checkSelected(t, store, "a")
	store.Update(threaded(conversation("a"), conversation("b"), conversation("c")))
	store.Select("c")

	// back to the top, as after clearing a filter
	store.FirstOnUpdate()
	store.Update(partial())
	checkUids(t, store, "a", "b")
	checkSelected(t, store, "a")
}

func TestNewFilterStopsTheOldList(t *testing.T) {
	store := testStore(t, config.UIConfig{ThreadingEnabled: true})
	store.Sort(nil, nil)
	first := action(t, store).(*types.FetchDirectoryThreaded)
	store.Sort(nil, nil)
	refresh := action(t, store).(*types.FetchDirectoryThreaded)
	if first.Context.Err() != nil {
		t.Fatal("a refresh stopped the same list")
	}
	store.SetFilter(&types.SearchCriteria{Terms: []string{"x"}})
	store.Sort(nil, nil)
	filtered := action(t, store).(*types.FetchDirectoryThreaded)
	if refresh.Context.Err() == nil || filtered.Context.Err() != nil {
		t.Fatal("the filter waits for the complete list")
	}
}
