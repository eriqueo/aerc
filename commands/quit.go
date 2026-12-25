package commands

import (
	"context"
	"fmt"
	"strings"

	"git.sr.ht/~rjarry/go-opt/v2"

	"git.sr.ht/~rjarry/aerc/app"
	"git.sr.ht/~rjarry/aerc/commands/mode"
)

type Quit struct {
	Force bool `opt:"-f" desc:"Quit without asking, even if something would be lost."`
}

func init() {
	Register(Quit{})
}

func (Quit) Description() string {
	return "Exit aerc."
}

func (Quit) Context() CommandContext {
	return GLOBAL
}

func (Quit) Aliases() []string {
	return []string{"quit", "q", "exit"}
}

type ErrorExit int

func (err ErrorExit) Error() string {
	return "exit"
}

func (q Quit) Execute(args []string) error {
	question := quitQuestion(mode.AtRisk())
	if q.Force || question == "" {
		return ErrorExit(1)
	}
	app.PushPrompt(app.NewPrompt(question, func(text string) {
		if text == "y" || text == "Y" {
			if err := app.Command([]string{":quit -f"}); err != nil {
				app.PushError(err.Error())
			}
		}
	}, func(context.Context, string) ([]opt.Completion, string) {
		return nil, ""
	}))
	return nil
}

// quitQuestion is empty if nothing would be lost. It has to fit a phone.
func quitQuestion(atRisk []mode.Reason) string {
	switch {
	case len(atRisk) == 0:
		return ""
	case len(atRisk) == 1 && atRisk[0] == mode.Undo:
		return "Undo ends when aerc closes. Quit? [y/N] "
	}
	names := make([]string, len(atRisk))
	for i, reason := range atRisk {
		names[i] = string(reason)
	}
	return fmt.Sprintf("Not finished: %s. Quit? [y/N] ", strings.Join(names, ", "))
}
