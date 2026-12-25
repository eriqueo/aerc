package send

import (
	"bytes"
	"fmt"
	"net/url"

	"git.sr.ht/~rjarry/go-opt/v2"
	"github.com/emersion/go-message/mail"

	"git.sr.ht/~rjarry/aerc/lib/spool"
)

// SendmailCommand returns the command that sends a message to rcpts. ok is
// false if the account uses a network protocol instead of a command.
func SendmailCommand(uri *url.URL, rcpts []*mail.Address) (args []string, ok bool, err error) {
	protocol, _, err := parseScheme(uri)
	if err != nil || protocol != "" {
		return nil, false, err
	}
	args = opt.SplitArgs(uri.Path)
	if len(args) == 0 {
		return nil, false, fmt.Errorf("no command specified")
	}
	for _, rcpt := range rcpts {
		args = append(args, rcpt.Address)
	}
	return args, true, nil
}

// Run gives the complete message to a command that sends it. The command does
// not depend on aerc: it reads a file, and entry records the result. The error
// is spool.ErrNotStarted if entry cannot do that and nothing was sent.
func Run(entry *spool.Entry, args []string, message []byte) error {
	// Mail wants CRLF at the end of every line.
	message = bytes.ReplaceAll(message, []byte("\r\n"), []byte("\n"))
	message = bytes.ReplaceAll(message, []byte("\n"), []byte("\r\n"))
	if err := entry.Write("input", message); err != nil {
		return fmt.Errorf("%w: %w", spool.ErrNotStarted, err)
	}
	output, err := entry.Run(nil, args...)
	if err != nil && output != "" {
		// The exit status alone does not tell what to do about it.
		return fmt.Errorf("%s (%w)", output, err)
	}
	return err
}
