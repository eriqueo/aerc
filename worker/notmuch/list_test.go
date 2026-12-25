//go:build notmuch
// +build notmuch

package notmuch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/models"
	notmuch "git.sr.ht/~rjarry/aerc/worker/notmuch/lib"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

type mailFile struct {
	id, from, subject string
	day               int
	replyTo           string
}

// testWorker returns a worker on a real notmuch database.
func testWorker(t *testing.T, mails ...mailFile) *worker {
	t.Helper()
	bin, err := exec.LookPath("notmuch")
	if err != nil {
		t.Skip("notmuch is not installed")
	}
	root := t.TempDir()
	cur := filepath.Join(root, "cur")
	for _, dir := range []string{"cur", "new", "tmp"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range mails {
		text := fmt.Sprintf("Message-ID: <%s>\nFrom: %s\nTo: me@test.example\n"+
			"Subject: %s\nDate: %02d Mar 2026 10:00:00 +0000\n",
			m.id, m.from, m.subject, m.day)
		if m.replyTo != "" {
			text += "In-Reply-To: <" + m.replyTo + ">\n"
		}
		err := os.WriteFile(filepath.Join(cur, m.id+":2,S"),
			[]byte(text+"\nhello\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	conf := filepath.Join(root, "notmuch-config")
	err = os.WriteFile(conf, []byte("[database]\npath="+root+
		"\n[user]\nprimary_email=me@test.example\n[new]\ntags=new\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOTMUCH_CONFIG", conf)
	if out, err := exec.Command(bin, "new", "--quiet").CombinedOutput(); err != nil {
		t.Fatalf("notmuch new: %v: %s", err, out)
	}
	w := &worker{
		w:                   types.NewWorker("test"),
		query:               "*",
		dynamicNameQueryMap: map[string]string{},
		db:                  notmuch.NewDB(root, nil),
	}
	if err := w.db.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.db.Close() })
	return w
}

func messages(w *worker, run func() error) ([]types.WorkerMessage, error) {
	err := run()
	var got []types.WorkerMessage
	for {
		select {
		case msg := <-types.WorkerMessages:
			got = append(got, msg)
		default:
			return got, err
		}
	}
}

func criterion(field types.SortField, reverse bool) []*types.SortCriterion {
	return []*types.SortCriterion{{Field: field, Reverse: reverse}}
}

var conversations = []mailFile{
	{"a1", "Zoe <zoe@test.example>", "Cabinets", 1, ""},
	{"b1", "Mia <mia@test.example>", "Windows", 2, ""},
	{"a2", "Adam <adam@test.example>", "Re: Cabinets", 9, "a1"},
	{"c1", "Bob <bob@test.example>", "Doors", 3, ""},
	{"c2", "Bob <bob@test.example>", "Doors", 4, ""},
}

func TestThreadsFollowSortOrder(t *testing.T) {
	w := testWorker(t, conversations...)
	for _, test := range []struct {
		name string
		sort []*types.SortCriterion
		// from the top of the list to the bottom
		want []models.UID
	}{
		{"newest reply first", criterion(types.SortDate, true), []models.UID{"a1", "c2", "c1", "b1"}},
		{"oldest first", criterion(types.SortDate, false), []models.UID{"a1", "b1", "c1", "c2"}},
		{"subject", criterion(types.SortSubject, false), []models.UID{"a1", "c1", "c2", "b1"}},
		{"subject reversed", criterion(types.SortSubject, true), []models.UID{"b1", "c1", "c2", "a1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := messages(w, func() error {
				return w.handleFetchDirectoryThreaded(&types.FetchDirectoryThreaded{
					Context: context.Background(), SortCriteria: test.sort,
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			var roots []models.UID
			for _, msg := range got {
				if msg, ok := msg.(*types.DirectoryThreaded); ok {
					for _, thread := range msg.Threads {
						roots = append([]models.UID{thread.Uid}, roots...)
					}
				}
			}
			if !reflect.DeepEqual(roots, test.want) {
				t.Fatalf("list = %q, want %q", roots, test.want)
			}
		})
	}
}

// The index and the message files must agree on the order.
func TestIndexedSortMatchesFiles(t *testing.T) {
	w := testWorker(t, append(conversations,
		mailFile{"d1", "\"Dunn, Carl\" <carl@test.example>", "re: aisles", 4, ""},
		mailFile{"e1", "plain@test.example", "=?utf-8?q?=C3=89tag=C3=A8re?=", 5, ""},
	)...)
	config.Ui = &config.UIConfig{}
	all, err := w.uidsFromQuery(context.Background(), "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []types.SortField{
		types.SortDate, types.SortSubject, types.SortFrom, types.SortRead,
	} {
		for _, reverse := range []bool{false, true} {
			criteria := criterion(field, reverse)
			want, err := w.sortFromFiles(context.Background(), all, criteria)
			if err != nil {
				t.Fatal(err)
			}
			got, err := w.sortedUids(context.Background(), "*", criteria)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(conversations)+2 || !reflect.DeepEqual(got, want) {
				t.Errorf("field %v reverse %v: index %q, files %q",
					field, reverse, got, want)
			}
		}
	}
}

func TestBadFilterNamesWhatWasTyped(t *testing.T) {
	w := testWorker(t, conversations...)
	_, err := messages(w, func() error {
		return w.handleFetchDirectoryThreaded(&types.FetchDirectoryThreaded{
			Context: context.Background(),
			Filter:  &types.SearchCriteria{Terms: []string{"date:nonsense.."}},
		})
	})
	if err == nil || !strings.Contains(err.Error(), "date:nonsense..") {
		t.Fatalf("error does not name the filter: %v", err)
	}
}

// Two folders may show the same query. A change must not fetch the list that is
// on screen more than once.
func TestChangeRefetchesOnlyTheOpenFolder(t *testing.T) {
	w := testWorker(t, conversations...)
	w.query = "tag:new"
	w.currentQueryName = "DO"
	w.nameQueryMap = map[string]string{
		"DO": "tag:new", "do": "tag:new", "state:do": "tag:new", "none": "tag:none",
	}
	got, err := messages(w, w.updateDirCounts)
	if err != nil {
		t.Fatal(err)
	}
	var refetched []string
	for _, msg := range got {
		if msg, ok := msg.(*types.DirectoryInfo); ok && msg.Refetch {
			refetched = append(refetched, msg.Info.Name)
		}
	}
	if !reflect.DeepEqual(refetched, []string{"DO"}) || len(got) != 1 {
		t.Fatalf("refetched %q, sent %d counts; want only the open folder",
			refetched, len(got))
	}

	// the other folders follow when the worker is idle
	counts := map[string]int{}
	for range 10 {
		got, _ := messages(w, func() error { w.countPendingDirs(); return nil })
		for _, msg := range got {
			info := msg.(*types.DirectoryInfo)
			if info.Refetch {
				t.Fatalf("%s: background count refetches the list", info.Info.Name)
			}
			counts[info.Info.Name] = info.Info.Exists
		}
		if len(w.pendingCounts) == 0 {
			break
		}
	}
	if want := map[string]int{"do": 5, "state:do": 5, "none": 0}; !reflect.DeepEqual(counts, want) {
		t.Fatalf("counts = %v, want %v", counts, want)
	}
}

func TestLongListStartsWithNewestThreads(t *testing.T) {
	var mails []mailFile
	for i := range 130 {
		mails = append(mails, mailFile{
			fmt.Sprintf("m%03d", i), "Bob <bob@test.example>", "Doors", 1 + i/10, "",
		})
	}
	w := testWorker(t, mails...)
	var got []types.WorkerMessage
	done := make(chan error, 1)
	go func() {
		done <- w.handleFetchDirectoryThreaded(&types.FetchDirectoryThreaded{
			Context: context.Background(), SortCriteria: criterion(types.SortDate, true),
		})
	}()
	for finished := false; !finished; {
		msg := <-types.WorkerMessages
		got = append(got, msg)
		_, finished = msg.(*types.Done)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	first, ok := got[0].(*types.DirectoryThreaded)
	if !ok || !first.Partial || len(first.Threads) != 100 {
		t.Fatalf("first reply is %T, want the 100 newest threads", got[0])
	}
	// the top row has its headers before the complete list is there
	top := first.Threads[99].Uid
	if info, ok := got[1].(*types.MessageInfo); !ok || info.Info.Uid != top {
		t.Fatalf("second reply is not the header of %q", top)
	}
	full, ok := got[len(got)-2].(*types.DirectoryThreaded)
	if !ok || full.Partial || len(full.Threads) != 130 || full.Threads[129].Uid != top {
		t.Fatal("the complete list did not follow")
	}
}

func TestMessageOpensWhileListIsLoading(t *testing.T) {
	w := testWorker(t, conversations...)
	// the list calls serveReads for every thread
	serve := func() (headers int) {
		for range 50 {
			got, _ := messages(w, func() error { w.serveReads("*"); return nil })
			for _, msg := range got {
				if _, ok := msg.(*types.MessageInfo); ok {
					headers++
				}
			}
			time.Sleep(time.Millisecond)
		}
		return headers
	}
	read := func() *types.FetchMessageHeaders {
		return &types.FetchMessageHeaders{
			Context: context.Background(), Uids: []models.UID{"a1"},
		}
	}
	w.w.PostAction(&types.ModifyLabels{Uids: []models.UID{"a1"}}, nil)
	w.w.PostAction(read(), nil)
	if n := serve(); n != 1 || len(w.deferred) != 1 {
		t.Fatalf("%d messages read, %d actions deferred; want 1, 1", n, len(w.deferred))
	}
	// a message that is about to move must not be read from its old place
	w.w.PostAction(&types.MoveMessages{Uids: []models.UID{"a1"}}, nil)
	w.w.PostAction(read(), nil)
	if n := serve(); n != 0 || len(w.deferred) != 2 {
		t.Fatalf("%d messages read, %d actions deferred; want 0, 2", n, len(w.deferred))
	}
	<-w.w.Actions()
}

// Commands use the revision to tell mail that arrived after the list was made
// from mail that the list does not show.
func TestListNamesItsRevision(t *testing.T) {
	w := testWorker(t, conversations...)
	for name, fetch := range map[string]func() error{
		"threads": func() error {
			return w.handleFetchDirectoryThreaded(&types.FetchDirectoryThreaded{Context: context.Background()})
		},
		"messages": func() error {
			return w.handleFetchDirectoryContents(&types.FetchDirectoryContents{Context: context.Background()})
		},
	} {
		got, err := messages(w, fetch)
		if err != nil {
			t.Fatal(err)
		}
		lists := 0
		for _, msg := range got {
			revision := ""
			switch msg := msg.(type) {
			case *types.DirectoryThreaded:
				revision = msg.Revision
			case *types.DirectoryContents:
				revision = msg.Revision
			default:
				continue
			}
			lists++
			uuid, lastmod, _ := strings.Cut(revision, " ")
			count := func(query string) string {
				out, err := exec.Command("notmuch", "--uuid="+uuid, "count", query).Output()
				if err != nil {
					t.Fatalf("%s: revision %q: %v", name, revision, err)
				}
				return strings.TrimSpace(string(out))
			}
			if err := exec.Command("notmuch", "tag", "+later", "id:c1").Run(); err != nil {
				t.Fatal(err)
			}
			if old := count("lastmod:0.." + lastmod); old != "4" {
				t.Fatalf("%s: %s messages are not newer than the list, want 4", name, old)
			}
			if err := exec.Command("notmuch", "tag", "-later", "id:c1").Run(); err != nil {
				t.Fatal(err)
			}
			break
		}
		if lists == 0 {
			t.Fatal("no list")
		}
	}
}
