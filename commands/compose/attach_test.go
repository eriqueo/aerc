package compose

import (
	"path/filepath"
	"testing"
)

func TestAttachMissingFileIsAnError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "quote.pdf")
	if err := (Attach{}).addPath(missing); err == nil {
		t.Fatal("reported success although nothing was attached")
	}
}
