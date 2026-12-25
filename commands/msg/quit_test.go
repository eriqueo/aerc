package msg

import (
	"errors"
	"slices"
	"testing"

	"git.sr.ht/~rockorager/vaxis"

	"git.sr.ht/~rjarry/aerc/app"
	"git.sr.ht/~rjarry/aerc/commands"
	"git.sr.ht/~rjarry/aerc/commands/mode"
	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/models"
)

func TestQuitAsksOnlyWhenSomethingWouldBeLost(t *testing.T) {
	r := newActRig(t)
	queue = actionQueue{}
	// Other tests leave drafts open, and one plays a killed aerc.
	for left := mode.AtRisk(); len(left) > 0; left = mode.AtRisk() {
		mode.NoQuitDone(left[0])
	}
	t.Cleanup(func() { queue = actionQueue{} })
	var ran []string
	app.Init(nil, func(cmd string, _ *config.AccountConfig, _ *models.MessageInfo) error {
		ran = append(ran, cmd)
		return nil
	}, nil, nil, nil)

	quit := func(force bool) bool {
		t.Helper()
		err := commands.Quit{Force: force}.Execute(nil)
		if err != nil && !errors.As(err, new(commands.ErrorExit)) {
			t.Fatal(err)
		}
		return err != nil
	}
	// answer types keys and returns what ran because of them.
	answer := func(keys string) []string {
		ran = nil
		for _, key := range keys {
			app.Drawable().Event(vaxis.Key{Keycode: key, Text: string(key)})
		}
		app.Drawable().Event(vaxis.Key{Keycode: vaxis.KeyEnter})
		return ran
	}
	asks := func(why string) {
		t.Helper()
		for _, no := range []string{"", "n"} {
			if quit(false) {
				t.Fatalf("%s: aerc closed without asking", why)
			}
			if got := answer(no); len(got) != 0 {
				t.Fatalf("%s: %q ran %q", why, no, got)
			}
		}
		quit(false)
		if got := answer("y"); !slices.Equal(got, []string{":quit -f"}) {
			t.Fatalf("%s: yes ran %q", why, got)
		}
		if !quit(true) {
			t.Fatalf("%s: -f asked", why)
		}
	}
	closes := func(why string) {
		t.Helper()
		if !quit(false) {
			t.Fatalf("%s: aerc asked because of %q", why, mode.AtRisk())
		}
	}

	closes("nothing happened yet")
	for _, reason := range []mode.Reason{mode.Draft, mode.Sending, mode.Saving} {
		mode.NoQuit(reason)
		asks(string(reason))
		mode.NoQuitDone(reason)
		closes(string(reason) + " is over")
	}

	mode.NoQuit(mode.Draft)
	mode.NoQuit(mode.Sending)
	if got := mode.AtRisk(); !slices.Equal(got, []mode.Reason{mode.Sending}) {
		t.Fatalf("one mail that is being sent is listed as %q", got)
	}
	mode.NoQuitDone(mode.Sending)
	mode.NoQuitDone(mode.Draft)

	queue.undoable = []*action{{store: r.store}}
	asks("an undo is possible")
	queue.undoable = nil
	closes("everything was undone")
}
