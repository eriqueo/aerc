package app

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mattn/go-runewidth"

	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib/log"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rockorager/vaxis"
)

// Notices are messages that must not be missed. The status line forgets its
// text on the next key press; a notice stays until it is dismissed with Esc.
type notices struct {
	sync.Mutex
	items []string
}

// Not part of Aerc, which is copied by value.
var pendingNotices notices

func (n *notices) push(text string) {
	n.Lock()
	n.items = append(n.items, text)
	n.Unlock()
}

func (n *notices) dismiss() bool {
	n.Lock()
	defer n.Unlock()
	if len(n.items) == 0 {
		return false
	}
	n.items = n.items[:len(n.items)-1]
	return true
}

// lines returns the newest notice wrapped to width.
func (n *notices) lines(width, height int) []string {
	n.Lock()
	defer n.Unlock()
	if len(n.items) == 0 || width < 1 || height < 1 {
		return nil
	}
	text := n.items[len(n.items)-1]
	hint := "Esc closes"
	if more := len(n.items) - 1; more > 0 {
		hint = fmt.Sprintf("Esc closes, %d more", more)
	}
	lines := strings.Split(runewidth.Wrap(text+" ["+hint+"]", width), "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	return lines
}

func PushNotice(text string) {
	log.Errorf("%s", text)
	pendingNotices.push(strings.Join(strings.Fields(text), " "))
	ui.Invalidate()
}

// Notices returns the texts that nobody dismissed yet, oldest first.
func Notices() []string {
	pendingNotices.Lock()
	defer pendingNotices.Unlock()
	return slices.Clone(pendingNotices.items)
}

// KeyFor returns the key bound to a command in the visible tab, or "".
func KeyFor(command string) string {
	for _, b := range aerc.getBindings().Bindings {
		if config.FormatKeyStrokes(b.Output) == command {
			return config.FormatKeyStrokes(b.Input)
		}
	}
	return ""
}

// inEditor tells whether keys belong to a program running in the tab.
func (aerc *Aerc) inEditor() bool {
	switch content := aerc.SelectedTabContent().(type) {
	case *Composer:
		return content.Bindings() == "compose::editor"
	case *Terminal:
		return true
	}
	return false
}

func (aerc *Aerc) dismissNotice(event vaxis.Key) bool {
	return event.Matches(vaxis.KeyEsc) && len(aerc.pendingKeys) == 0 &&
		!aerc.inEditor() && pendingNotices.dismiss()
}

func (aerc *Aerc) drawNotices(ctx *ui.Context) {
	bottom, height := ctx.Height()-1, max(1, ctx.Height()/3)
	if aerc.inEditor() {
		// Leave the program its screen; only borrow the status line.
		bottom, height = ctx.Height(), 1
	}
	lines := pendingNotices.lines(ctx.Width(), height)
	if len(lines) == 0 || bottom < len(lines) {
		return
	}
	style := aerc.SelectedAccountUiConfig().GetStyle(config.STYLE_STATUSLINE_ERROR)
	for i, line := range lines {
		y := bottom - len(lines) + i
		ctx.Fill(0, y, ctx.Width(), 1, ' ', style)
		ctx.Printf(0, y, style, "%s", line)
	}
}
