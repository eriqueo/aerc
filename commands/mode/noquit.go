package mode

import "sync"

// Reason is why quitting now would lose something.
type Reason string

const (
	Sending Reason = "mail being sent"
	Saving  Reason = "change not saved"
	Draft   Reason = "unsent mail"
	Undo    Reason = "undo"
)

var (
	mu     sync.Mutex
	noquit = make(map[Reason]int)
)

// NoQuit makes :quit ask before it exits (unless the force option is used).
func NoQuit(reason Reason) {
	mu.Lock()
	defer mu.Unlock()
	noquit[reason]++
}

// NoQuitDone ends one NoQuit with the same reason.
func NoQuitDone(reason Reason) {
	mu.Lock()
	defer mu.Unlock()
	noquit[reason]--
}

// CanUndo tells if :undo has something to do. Set by the owner of the undo list.
var CanUndo = func() bool { return false }

// AtRisk lists what quitting now would lose, worst first. It must be called
// from the UI thread.
func AtRisk() []Reason {
	mu.Lock()
	defer mu.Unlock()
	var reasons []Reason
	for _, reason := range []Reason{Sending, Saving, Draft} {
		count := noquit[reason]
		if reason == Draft {
			// The mail that is being sent still counts as a draft.
			count -= noquit[Sending]
		}
		if count > 0 {
			reasons = append(reasons, reason)
		}
	}
	if CanUndo() {
		reasons = append(reasons, Undo)
	}
	return reasons
}
