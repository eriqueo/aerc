package app

import (
	"testing"

	"git.sr.ht/~rjarry/aerc/config"
)

func TestWhichKeyShowsPlainCommand(t *testing.T) {
	for command, want := range map[string]string{
		":next-tab<Enter>":                   "next-tab",
		":filter<space>":                     "filter",
		":term /nix/store/x/bin/less<Enter>": "term less",
	} {
		b, err := config.ParseBinding("<space>x", command, "")
		if err != nil {
			t.Fatal(err)
		}
		wk := newWhichKey(&config.UIConfig{}, []*config.Binding{b}, 1)
		if got := wk.entries[0].desc; got != want {
			t.Errorf("%q is labeled %q, want %q", command, got, want)
		}
	}
}
