package app

import (
	"testing"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

func setUi(t *testing.T, conf config.UIConfig) {
	t.Helper()
	old := *config.Ui
	*config.Ui = conf
	t.Cleanup(func() { *config.Ui = old })
}

func TestClickIgnoresColumnHeaders(t *testing.T) {
	_, dirs := selectionAccount(t)
	conf := *config.Ui
	conf.IndexHeaders = true
	setUi(t, conf)
	store, _ := dirs.MsgStore("Inbox")
	list := &MessageList{spinner: &Spinner{frame: -1}}
	list.SetStore(store)
	// the messages arrive after the folder is shown
	store.Update(&types.DirectoryContents{Uids: []models.UID{"a", "b"}})

	for _, test := range []struct {
		row, index int
		ok         bool
	}{{0, 0, false}, {1, 0, true}, {2, 1, true}, {3, 0, false}} {
		index, ok := list.Clicked(0, test.row)
		if index != test.index || ok != test.ok {
			t.Errorf("click on row %d = message %d, %v; want %d, %v",
				test.row, index, ok, test.index, test.ok)
		}
	}
}

func TestDeepRepliesStopIndenting(t *testing.T) {
	selectionAccount(t)
	conf := *config.Ui
	conf.ThreadPrefixIndent = " "
	conf.ThreadPrefixTip = ">"
	conf.ThreadPrefixLastSibling = "└─"
	conf.ThreadMaxIndent = 3
	setUi(t, conf)
	thread := &types.Thread{Uid: "root"}
	var width []int
	for range 6 {
		child := &types.Thread{Uid: "reply"}
		thread.AddChild(child)
		thread = child
		width = append(width, len([]rune(threadPrefix(thread, false, true))))
	}
	if width[1] <= width[0] || width[2] <= width[1] {
		t.Fatalf("replies are not indented: %v", width)
	}
	if width[3] != width[2] || width[5] != width[2] {
		t.Fatalf("replies keep indenting after the third level: %v", width)
	}
}

func TestNarrowTerminalHidesSidebar(t *testing.T) {
	acct, _ := selectionAccount(t)
	conf := *config.Ui
	conf.SidebarWidth = 22
	conf.NarrowWidth = 80
	setUi(t, conf)
	for width, want := range map[int]int{48: 0, 79: 0, 80: 22, 140: 22} {
		acct.width = width
		if got := acct.sidebarWidth(); got != want {
			t.Errorf("sidebar is %d wide at %d columns, want %d", got, width, want)
		}
	}
}
