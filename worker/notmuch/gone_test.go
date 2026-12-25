//go:build notmuch
// +build notmuch

package notmuch

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

// A sync can remove a message while the list or a viewer still shows it.
// Whatever is pressed next must fail with an error, not take aerc down.
func TestActingOnRemovedMessageIsAnError(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, "notmuch-config")
	t.Setenv("NOTMUCH_CONFIG", conf)
	text := "[database]\npath=" + root + "\n[user]\nprimary_email=y@example.invalid\n"
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"cur", "new", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, "Archive", sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("notmuch", "new").CombinedOutput(); err != nil {
		t.Fatalf("notmuch new: %v\n%s", err, out)
	}
	backend, err := NewWorker(types.NewWorker("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	w := backend.(*worker)
	if err := w.handleMessage(&types.Configure{Config: &config.AccountConfig{
		Name: "synthetic", Source: "notmuch://" + root,
		Params: map[string]string{"maildir-store": root},
	}}); err != nil {
		t.Fatal(err)
	}
	gone := []models.UID{"gone"}
	for _, msg := range []types.WorkerMessage{
		&types.MoveMessages{Destination: "Archive", Uids: gone},
		&types.CopyMessages{Destination: "Archive", Uids: gone},
		&types.DeleteMessages{Uids: gone},
		&types.ModifyLabels{Uids: gone, Add: []string{"x"}},
		&types.FlagMessages{Uids: gone, Flags: models.SeenFlag, Enable: true},
		&types.AnsweredMessages{Uids: gone, Answered: true},
		&types.ForwardedMessages{Uids: gone, Forwarded: true},
		&types.FetchMessageHeaders{Uids: gone},
		&types.FetchMessageFlags{Uids: gone},
		&types.FetchFullMessages{Uids: gone},
		&types.FetchMessageBodyPart{Uid: "gone", Part: []int{1}},
	} {
		t.Run(fmt.Sprintf("%T", msg), func(t *testing.T) {
			failed, done := w.handleMessage(msg) != nil, false
			for {
				select {
				case answer := <-types.WorkerMessages:
					switch answer := answer.(type) {
					case *types.Error:
						failed = true
					case *types.Done:
						_, fetch := msg.(*types.FetchMessageHeaders)
						done = !fetch // answers per message
					case *types.MessageInfo:
						failed = failed || answer.Info.Error != nil
					}
					continue
				default:
				}
				break
			}
			if !failed || done {
				t.Fatal("reported success for a message that is gone")
			}
		})
	}
}
