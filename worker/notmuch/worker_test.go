//go:build notmuch
// +build notmuch

package notmuch

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

// mailbox is a real notmuch database over a synthetic maildir.
type mailbox struct {
	t    *testing.T
	root string
}

func newMailbox(t *testing.T) *mailbox {
	t.Helper()
	m := &mailbox{t: t, root: t.TempDir()}
	conf := filepath.Join(m.root, "notmuch-config")
	t.Setenv("NOTMUCH_CONFIG", conf)
	// notmuch also runs hooks from the user's home, whatever its config says.
	t.Setenv("HOME", filepath.Join(m.root, ".home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(m.root, ".home", "config"))
	text := "[database]\npath=" + m.root + "\n[user]\nprimary_email=y@example.invalid\n[new]\ntags=\n"
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"Inbox", "Other", "Archive"} {
		for _, sub := range []string{"cur", "new", "tmp"} {
			if err := os.MkdirAll(filepath.Join(m.root, dir, sub), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	return m
}

func (m *mailbox) notmuch(args ...string) string {
	m.t.Helper()
	cmd := exec.Command("notmuch", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		m.t.Fatalf("notmuch %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// add files a message; parent is empty or the ID of an earlier message.
func (m *mailbox) add(folder, id string, day int, parent string) {
	m.t.Helper()
	text := fmt.Sprintf("From: x@example.invalid\nTo: y@example.invalid\nSubject: s\n"+
		"Date: %d Nov 2026 10:00:00 +0000\nMessage-ID: <%s>\n", day, id)
	if parent != "" {
		text += "References: <" + parent + ">\n"
	}
	path := filepath.Join(m.root, folder, "cur", id+":2,")
	if err := os.WriteFile(path, []byte(text+"\nbody\n"), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

func (m *mailbox) thread(id string) string {
	return strings.TrimPrefix(m.notmuch("search", "--output=threads", "id:"+id), "thread:")
}

func (m *mailbox) worker(all string) *worker {
	m.t.Helper()
	backend, err := NewWorker(types.NewWorker("synthetic"))
	if err != nil {
		m.t.Fatal(err)
	}
	w := backend.(*worker)
	if err := w.handleMessage(&types.Configure{Config: &config.AccountConfig{
		Name: "synthetic", Source: "notmuch://" + m.root,
		Params: map[string]string{"maildir-store": m.root},
	}}); err != nil {
		m.t.Fatal(err)
	}
	w.nameQueryMap = map[string]string{"all": all}
	w.currentQueryName = "Inbox"
	return w
}

func (m *mailbox) files(folder string) []string {
	m.t.Helper()
	entries, err := os.ReadDir(filepath.Join(m.root, folder, "cur"))
	if err != nil {
		m.t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name()[:len(e.Name())-len(":2,")])
	}
	return names
}

func posted() []types.WorkerMessage {
	var out []types.WorkerMessage
	for {
		select {
		case msg := <-types.WorkerMessages:
			out = append(out, msg)
		default:
			return out
		}
	}
}

func TestResolveThreadMessagePicksNewestVisible(t *testing.T) {
	m := newMailbox(t)
	m.add("Inbox", "first", 10, "")
	m.add("Inbox", "latest", 11, "first")
	m.add("Inbox", "draft", 13, "latest")
	m.add("Inbox", "trashed", 14, "latest")
	m.add("Inbox", "unrelated", 20, "")
	m.add("Inbox", "only-draft", 21, "")
	m.notmuch("new")
	m.notmuch("tag", "+draft", "--", "id:draft or id:only-draft")
	m.notmuch("tag", "+trash", "--", "id:trashed")
	thread, hidden := m.thread("first"), m.thread("only-draft")

	for _, test := range []struct {
		visibility, thread, want string
	}{
		{"not tag:trash", thread, "latest"},
		{"", thread, "trashed"},
		{"not tag:trash", hidden, ""},
	} {
		w := m.worker(test.visibility)
		if err := w.handleMessage(&types.ResolveThreadMessage{ThreadID: test.thread}); err != nil {
			t.Fatal(err)
		}
		msgs := posted()
		if len(msgs) != 2 {
			t.Fatalf("answers = %#v", msgs)
		}
		if _, ok := msgs[1].(*types.Done); !ok {
			t.Fatalf("last answer = %T, want Done", msgs[1])
		}
		got := ""
		switch msg := msgs[0].(type) {
		case *types.ResolvedThreadMessage:
			got = string(msg.Info.Uid)
			if msg.Info.Envelope == nil || msg.Info.Envelope.MessageId != got {
				t.Fatalf("resolved %q with the wrong headers", got)
			}
		case *types.Error:
		default:
			t.Fatalf("answer = %T", msg)
		}
		if got != test.want {
			t.Fatalf("visible %q: resolved %q, want %q", test.visibility, got, test.want)
		}
	}
}

func TestMoveReportsOnlyWhatMoved(t *testing.T) {
	refuse, inFolder := types.Refuse, types.ActDir
	for name, test := range map[string]struct {
		uids     []models.UID
		strategy *types.MultiFileStrategy
		moved    []models.UID
		archive  []string
		fails    bool
	}{
		"all": {[]models.UID{"one", "two"}, nil, []models.UID{"one", "two"}, []string{"one", "two"}, false},
		"stops at the first failure": {
			[]models.UID{"one", "twice", "two"}, nil, []models.UID{"one"}, []string{"one"}, true,
		},
		"copies in two folders are refused": {
			[]models.UID{"twice", "one"}, &refuse, nil, []string{}, true,
		},
		"explicit strategy wins": {
			[]models.UID{"twice"}, &inFolder, []models.UID{"twice"}, []string{"twice"}, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMailbox(t)
			m.add("Inbox", "one", 10, "")
			m.add("Inbox", "two", 11, "")
			m.add("Inbox", "twice", 12, "")
			m.add("Other", "twice", 12, "")
			m.notmuch("new")
			w := m.worker("")
			err := w.handleMessage(&types.MoveMessages{
				Destination: "Archive", Uids: test.uids, MultiFileStrategy: test.strategy,
			})
			if (err != nil) != test.fails {
				t.Fatalf("error = %v, want failure %v", err, test.fails)
			}
			var moved []models.UID
			done := 0
			for _, msg := range posted() {
				switch msg := msg.(type) {
				case *types.MessagesDeleted:
					if len(msg.Uids) == 0 {
						t.Fatal("reported an empty move")
					}
					moved = append(moved, msg.Uids...)
				case *types.Done:
					done++
				}
			}
			if !reflect.DeepEqual(moved, test.moved) {
				t.Fatalf("reported %v moved, want %v", moved, test.moved)
			}
			if (done == 1) == test.fails {
				t.Fatalf("%d Done answers, failure %v", done, test.fails)
			}
			if got := m.files("Archive"); !reflect.DeepEqual(got, test.archive) {
				t.Fatalf("archive holds %v, want %v", got, test.archive)
			}
			if got := m.files("Other"); !reflect.DeepEqual(got, []string{"twice"}) {
				t.Fatalf("other folder holds %v", got)
			}
		})
	}
}
