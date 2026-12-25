package send

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSendmailFailureSaysWhy(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "sendmail")
	script := "#!/bin/sh\ncat >/dev/null\necho '550 no such mailbox' >&2\nexit 67\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := newSendmailSender(&url.URL{Path: bin}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err == nil || !strings.Contains(err.Error(), "550 no such mailbox") {
		t.Fatalf("error = %v, want the reason from the command", err)
	}
}
