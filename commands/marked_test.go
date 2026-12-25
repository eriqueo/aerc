package commands

import (
	"slices"
	"testing"

	"github.com/emersion/go-message/mail"

	"git.sr.ht/~rjarry/aerc/app"
	"git.sr.ht/~rjarry/aerc/config"
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/templates"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/handlers"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

type idleBackend struct{}

func (idleBackend) Run()                               {}
func (idleBackend) Capabilities() *models.Capabilities { return &models.Capabilities{} }
func (idleBackend) PathSeparator() string              { return "/" }

type viewedMessage struct {
	lib.MessageView
	info *models.MessageInfo
}

func (v viewedMessage) MessageInfo() *models.MessageInfo       { return v.info }
func (v viewedMessage) MessageDetails() *models.MessageDetails { return nil }
func (v viewedMessage) BodyStructure() *models.BodyStructure {
	return &models.BodyStructure{MIMEType: "image", MIMESubType: "png"}
}

// The open message is the target, whatever is marked in the list behind it.
func TestViewerActsOnTheOpenMessage(t *testing.T) {
	handlers.RegisterWorkerFactory("idle", func(*types.Worker) (types.Backend, error) {
		return idleBackend{}, nil
	})
	config.Ui.StyleSetName, config.Ui.StyleSetDirs = "default", []string{"../stylesets"}
	if err := config.Ui.LoadStyle(); err != nil {
		t.Fatal(err)
	}
	title, err := templates.ParseTemplate("title", "mail")
	if err != nil {
		t.Fatal(err)
	}
	config.Ui.TabTitleAccount = title
	config.Accounts = []*config.AccountConfig{{
		Name: "mail", Source: "idle://", From: &mail.Address{},
	}}
	defer func() { config.Accounts = nil }()
	app.Init(nil, nil, nil, nil, nil)
	acct, err := app.Account("mail")
	if err != nil {
		t.Fatal(err)
	}
	store := lib.NewMessageStore(acct.Worker(), "inbox",
		func() *config.UIConfig { return config.Ui },
		nil, nil, nil, nil, nil, nil, nil)
	store.Configure(nil)
	store.Update(&types.DirectoryContents{Uids: []models.UID{"marked", "open"}})
	store.Marker().Mark("marked")
	acct.Messages().SetStore(store)

	mv, err := app.NewMessageViewer(acct, viewedMessage{
		info: &models.MessageInfo{Uid: "open", Envelope: &models.Envelope{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if uids, err := MarkedOrSelected(acct); err != nil || !slices.Equal(uids, []models.UID{"marked"}) {
		t.Fatalf("the list acts on %q (%v), want the marked message", uids, err)
	}
	if uids, err := MarkedOrSelected(mv); err != nil || !slices.Equal(uids, []models.UID{"open"}) {
		t.Fatalf("the viewer acts on %q (%v), want the open message", uids, err)
	}

	// G jumps to a row whose headers are not loaded yet.
	store.Marker().ClearVisualMark()
	store.Marker().Unmark("marked")
	store.Select("open")
	if uids, err := MarkedOrSelected(acct); err != nil || !slices.Equal(uids, []models.UID{"open"}) {
		t.Fatalf("the key press on a row that is still loading was dropped: %q (%v)", uids, err)
	}
}
