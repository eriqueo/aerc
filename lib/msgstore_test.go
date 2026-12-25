package lib

import (
	"slices"
	"testing"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib/iterator"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

// aerc shows the end of the list on top: listOf("old", "new") has "new" first.
func listOf(uids ...models.UID) *types.DirectoryContents {
	return &types.DirectoryContents{Uids: uids}
}

func threadedStore(uids ...models.UID) *MessageStore {
	store := NewMessageStore(types.NewWorker("test"), "inbox",
		func() *config.UIConfig { return &config.UIConfig{} },
		nil, nil, nil, nil, nil, nil, nil)
	store.iterFactory = iterator.NewFactory(false)
	store.buildThreads, store.threadedView = true, true
	store.Update(listOf(uids...))
	store.Select(uids[0])
	return store
}

func wantRows(t *testing.T, store *MessageStore, want ...models.UID) {
	t.Helper()
	if got := store.Uids(); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestWithheldRowsStayHiddenUntilReleased(t *testing.T) {
	store := threadedStore("bottom", "middle", "top")
	store.Select("middle")
	store.Withhold([]models.UID{"middle"})
	wantRows(t, store, "bottom", "top")
	if got := store.SelectedUid(); got != "bottom" {
		t.Fatalf("cursor on %q, want the row below", got)
	}
	// a sync refreshes the list while the action still runs
	store.Update(listOf("bottom", "middle", "top", "new"))
	wantRows(t, store, "bottom", "top", "new")
	// the action failed
	store.Release([]models.UID{"middle"})
	wantRows(t, store, "bottom", "middle", "top", "new")
}

func TestWithholdBottomRowMovesCursorUp(t *testing.T) {
	store := threadedStore("bottom", "middle", "top")
	store.Select("bottom")
	store.Withhold([]models.UID{"bottom"})
	if got := store.SelectedUid(); got != "middle" {
		t.Fatalf("cursor on %q, want the row above", got)
	}
}

func TestSettledRowsLeaveWithTheNextRefresh(t *testing.T) {
	store := threadedStore("a", "b")
	store.Withhold([]models.UID{"a"})
	store.Settle([]models.UID{"a"})
	wantRows(t, store, "b")
	store.Update(listOf("b"))
	wantRows(t, store, "b")
	store.Update(listOf("a", "b")) // undone from elsewhere
	wantRows(t, store, "a", "b")
}

func TestCursorStaysOnMessageWhenMailArrives(t *testing.T) {
	store := threadedStore("bottom", "middle", "top")
	store.Select("top")
	store.NextPrev(1)
	if got := store.SelectedUid(); got != "middle" {
		t.Fatalf("cursor on %q, want middle", got)
	}
	// late mail sorts below the cursor and shifts every position
	store.Update(listOf("late", "bottom", "middle", "top", "new"))
	if got := store.SelectedUid(); got != "middle" {
		t.Fatalf("arriving mail moved the cursor from middle to %q", got)
	}
}

func TestFetchFullAnswersEveryCaller(t *testing.T) {
	store := threadedStore("a")
	answered := 0
	for range 2 {
		store.FetchFull([]models.UID{"a"}, func(*types.FullMessage) { answered++ })
	}
	store.Update(&types.FullMessage{Content: &models.FullMessage{Uid: "a"}})
	if answered != 2 {
		t.Fatalf("%d of 2 callers got the message", answered)
	}
}
