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
		"DO": "tag:new", "do": "tag:new", "state:do": "tag:new",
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
	if !reflect.DeepEqual(refetched, []string{"DO"}) {
		t.Fatalf("refetched %q, want only the open folder", refetched)
	}
}
