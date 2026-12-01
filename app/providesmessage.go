package app

import (
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rjarry/aerc/models"
)

type PartInfo struct {
	Index []int
	Msg   *models.MessageInfo
	Part  *models.BodyStructure
	Links []string
}

type ProvidesMessage interface {
	ui.Drawable
	Store() *lib.MessageStore
	SelectedAccount() *AccountView
	SelectedMessage() (*models.MessageInfo, error)
	SelectedMessagePart() *PartInfo
}

// MessageInQuery binds a resolved message to its own account and query store.
// The account's folder list can still be loading when a startup command runs.
func (acct *AccountView) MessageInQuery(query string, info *models.MessageInfo) ProvidesMessage {
	return queryMessage{AccountView: acct, store: acct.newStore(query), info: info}
}

type queryMessage struct {
	*AccountView
	store *lib.MessageStore
	info  *models.MessageInfo
}

func (m queryMessage) Store() *lib.MessageStore                      { return m.store }
func (m queryMessage) SelectedMessage() (*models.MessageInfo, error) { return m.info, nil }
func (queryMessage) SelectedMessagePart() *PartInfo                  { return nil }

type ProvidesMessages interface {
	ui.Drawable
	Store() *lib.MessageStore
	SelectedAccount() *AccountView
	SelectedMessage() (*models.MessageInfo, error)
	MarkedMessages() ([]models.UID, error)
}
