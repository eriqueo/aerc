package msg

import (
	"errors"
	"fmt"
	"regexp"

	"git.sr.ht/~rjarry/aerc/app"
	"git.sr.ht/~rjarry/aerc/commands"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

type composeThread struct {
	Action string `opt:"action" desc:"reply or forward"`
	Thread string `opt:"thread" metavar:"<thread-id>" desc:"Bare notmuch thread ID."`
}

var threadIDPattern = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

func init() { commands.Register(composeThread{}) }

func (composeThread) Aliases() []string                { return []string{"compose-thread"} }
func (composeThread) Context() commands.CommandContext { return commands.GLOBAL }
func (composeThread) Description() string {
	return "Reply to or forward the newest visible message in a notmuch thread."
}

func (c composeThread) Execute([]string) error {
	if c.Action != "reply" && c.Action != "forward" {
		return errors.New("compose-thread expects reply or forward")
	}
	if !threadIDPattern.MatchString(c.Thread) {
		return errors.New("compose-thread requires a bare lowercase hexadecimal thread ID")
	}
	// Thread IDs are local to each database. An arbitrary selected account
	// could resolve the same ID to an unrelated conversation.
	var acct *app.AccountView
	for _, name := range app.AccountNames() {
		view, err := app.Account(name)
		if err != nil {
			return err
		}
		if view.AccountConfig().Backend == "notmuch" {
			if acct != nil {
				return errors.New("compose-thread requires an unambiguous notmuch account")
			}
			acct = view
		}
	}
	if acct == nil || acct.Worker() == nil {
		return errors.New("compose-thread requires a notmuch account")
	}
	release := app.HoldKeys()
	acct.Worker().PostAction(&types.ResolveThreadMessage{ThreadID: c.Thread}, func(response types.WorkerMessage) {
		defer release()
		if result, ok := response.(*types.ResolvedThreadMessage); ok {
			source := acct.MessageInQuery("thread:"+c.Thread, result.Info)
			var err error
			if c.Action == "reply" {
				// A thread ID identifies a message, not which physical copy
				// to move if the user later requests send-and-archive.
				strategy := types.Refuse
				err = (reply{}).compose([]string{"reply"}, source, &strategy)
			} else {
				err = (forward{AttachAll: true}).compose(source)
			}
			if err != nil {
				app.PushError(fmt.Sprintf("compose-thread: %v", err))
			}
		}
	})
	return nil
}
