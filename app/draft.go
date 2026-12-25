package app

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"git.sr.ht/~rjarry/aerc/commands/mode"
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/log"
	"git.sr.ht/~rjarry/aerc/lib/spool"
	"git.sr.ht/~rjarry/aerc/lib/ui"
)

// Everything needed to reopen a draft after aerc was killed lives next to the
// text the editor writes: <state>/aerc/drafts/<id>/{aerc-compose.eml,draft.json}
const (
	draftKind = "drafts"
	draftBody = "aerc-compose.eml"
	draftInfo = "draft.json"
)

type draftPart struct {
	Path      string            `json:",omitempty"` // attached file
	Name      string            `json:",omitempty"`
	File      string            `json:",omitempty"` // data copied into the entry
	MimeType  string            `json:",omitempty"`
	Params    map[string]string `json:",omitempty"`
	Converted bool              `json:",omitempty"`
}

type draftState struct {
	Account     string
	Header      string
	EditHeaders bool
	Attachments []draftPart
	TextParts   []draftPart
	Sign        bool
	Encrypt     bool
	Sending     bool
}

type savedDraft struct {
	draftState
	// The state before any edit, to tell work from an untouched composer.
	PristineState string
	PristineBody  string
}

// newDraftEntry falls back to the temporary directory: a full or read-only
// state directory must not stop anyone from writing mail.
func newDraftEntry() (entry *spool.Entry, unprotected bool, err error) {
	entry, err = spool.Create(draftKind)
	if err == nil {
		return entry, false, nil
	}
	reason := err
	if entry, err = spool.CreateTemp(); err != nil {
		return nil, true, reason
	}
	pushUnprotected(reason)
	return entry, true, nil
}

func pushUnprotected(err error) {
	PushNotice(fmt.Sprintf("This draft is not protected against a crash: %v", err))
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (c *Composer) draftState() (*draftState, error) {
	h := c.header.Copy()
	names := make([]string, 0, len(c.editors))
	for name := range c.editors {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		c.editors[name].storeInto(&h)
	}
	// Regenerated on every send attempt; they are not something the user typed.
	h.Del("Message-Id")
	h.Del("Date")
	var raw bytes.Buffer
	if err := textproto.WriteHeader(&raw, h.Header.Header); err != nil {
		return nil, err
	}
	s := &draftState{
		Account: c.acct.Name(), Header: raw.String(), EditHeaders: c.editHeaders,
		Sign: c.sign, Encrypt: c.encrypt, Sending: c.sending,
	}
	for _, a := range c.attachments {
		pa, ok := a.(*lib.PartAttachment)
		if !ok {
			s.Attachments = append(s.Attachments, draftPart{Path: a.Name()})
			continue
		}
		p, err := c.draftPart(pa.Part())
		if err != nil {
			return nil, err
		}
		p.Name = pa.Name()
		s.Attachments = append(s.Attachments, p)
	}
	for _, part := range c.textParts {
		p, err := c.draftPart(part)
		if err != nil {
			return nil, err
		}
		s.TextParts = append(s.TextParts, p)
	}
	return s, nil
}

func (c *Composer) draftPart(part *lib.Part) (draftPart, error) {
	p := draftPart{
		MimeType: part.MimeType, Params: part.Params, Converted: part.Converted,
	}
	if part.Converted {
		return p, nil // rebuilt from the text
	}
	file, ok := c.partFiles[part]
	if !ok {
		file = fmt.Sprintf("part-%d", len(c.partFiles))
		if err := c.draft.Write(file, part.Data); err != nil {
			return p, err
		}
		if c.partFiles == nil {
			c.partFiles = make(map[*lib.Part]string)
		}
		c.partFiles[part] = file
	}
	p.File = file
	return p, nil
}

// saveDraft records recipients, subject and attachments when they changed. It
// runs on every draw, which follows every change a user can make.
func (c *Composer) saveDraft() {
	if c.draft == nil || c.email == nil {
		return
	}
	s, err := c.draftState()
	if err == nil {
		var state []byte
		state, err = json.Marshal(s)
		if err == nil && digest(state) == c.savedDraft {
			return
		}
		if err == nil {
			if c.pristineState == "" {
				body, _ := os.ReadFile(c.email.Name())
				c.pristineState = digest(state)
				c.pristineBody = digest(body)
			}
			var data []byte
			data, err = json.Marshal(&savedDraft{
				*s, c.pristineState, c.pristineBody,
			})
			if err == nil {
				err = c.draft.Write(draftInfo, data)
			}
			if err == nil {
				c.savedDraft = digest(state)
				return
			}
		}
	}
	if !c.draftFailed {
		c.draftFailed = true
		pushUnprotected(err)
	}
}

// SetSending records that delivery started, so that a draft recovered after a
// crash is not mistaken for one that was never sent.
func (c *Composer) SetSending(sending bool) {
	c.sending = sending
	c.saveDraft()
}

// RecoverDrafts reopens, in background tabs on the review screen, every draft
// that a killed aerc left behind.
func RecoverDrafts() {
	var subjects []string
	for _, entry := range spool.Orphans(draftKind) {
		c, err := recoverComposer(entry)
		switch {
		case errors.Is(err, errPristine):
			if err := entry.Remove(); err != nil {
				log.Warnf("draft %s: %v", entry.Dir, err)
			}
			continue
		case err != nil:
			entry.Release()
			PushNotice(fmt.Sprintf("Could not reopen a draft: %v. Its text is in %s",
				err, entry.Path(draftBody)))
			continue
		}
		subject, _ := c.header.Text("subject")
		if subject == "" {
			subject = "(no subject)"
		}
		c.Tab = NewBackgroundTab(c, "Recovered: "+subject)
		if c.wasSending {
			PushNotice(fmt.Sprintf("aerc stopped while sending %q. "+
				"Check Sent before you send it again.", subject))
		}
		subjects = append(subjects, fmt.Sprintf("%q", subject))
	}
	switch len(subjects) {
	case 0:
	case 1:
		PushNotice("Recovered an unsent draft, open in the next tab: " + subjects[0])
	default:
		PushNotice(fmt.Sprintf("Recovered %d unsent drafts, open in the next tabs: %s",
			len(subjects), strings.Join(subjects, ", ")))
	}
}

var errPristine = errors.New("draft was never edited")

func recoverComposer(entry *spool.Entry) (*Composer, error) {
	body, err := entry.Read(draftBody)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	raw, err := entry.Read(draftInfo)
	if os.IsNotExist(err) && len(bytes.TrimSpace(body)) == 0 {
		return nil, errPristine
	} else if err != nil {
		return nil, err
	}
	var saved savedDraft
	if err := json.Unmarshal(raw, &saved); err != nil {
		return nil, err
	}
	state, err := json.Marshal(&saved.draftState)
	if err != nil {
		return nil, err
	}
	if digest(state) == saved.PristineState && digest(body) == saved.PristineBody {
		return nil, errPristine
	}

	acct, err := Account(saved.Account)
	if err != nil {
		if acct = SelectedAccount(); acct == nil {
			return nil, err
		}
	}
	th, err := textproto.ReadHeader(bufio.NewReader(strings.NewReader(saved.Header)))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	h := new(mail.Header)
	h.Header.Header = th

	email, err := os.OpenFile(entry.Path(draftBody), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	c := &Composer{
		acct:          acct,
		acctConfig:    acct.AccountConfig(),
		seldir:        acct.Directories().Selected(),
		header:        h,
		email:         email,
		worker:        acct.Worker(),
		editHeaders:   saved.EditHeaders,
		draft:         entry,
		pristineState: saved.PristineState,
		pristineBody:  saved.PristineBody,
		wasSending:    saved.Sending,
	}
	for _, p := range saved.TextParts {
		part, err := c.loadPart(p)
		if err != nil {
			return nil, err
		}
		c.textParts = append(c.textParts, part)
	}
	for _, p := range saved.Attachments {
		if p.Path != "" {
			c.attachments = append(c.attachments, lib.NewFileAttachment(p.Path))
			continue
		}
		part, err := c.loadPart(p)
		if err != nil {
			return nil, err
		}
		c.attachments = append(c.attachments, lib.NewPartAttachment(part, p.Name))
	}
	if err := c.setupFor(acct); err != nil {
		return nil, err
	}
	if saved.Sign {
		if err := c.SetSign(true); err != nil {
			log.Warnf("cannot sign the recovered draft: %v", err)
		}
	}
	if saved.Encrypt {
		c.SetEncrypt(true)
	}
	c.review = newReviewMessage(c, nil)
	c.updateGrid()
	c.saveDraft()
	mode.NoQuit()
	return c, nil
}

func (c *Composer) loadPart(p draftPart) (*lib.Part, error) {
	if p.Converted {
		return lib.NewPart(p.MimeType, p.Params, nil)
	}
	data, err := c.draft.Read(filepath.Base(p.File))
	if err != nil {
		return nil, err
	}
	part, err := lib.NewPart(p.MimeType, p.Params, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if c.partFiles == nil {
		c.partFiles = make(map[*lib.Part]string)
	}
	c.partFiles[part] = p.File
	return part, nil
}

// closeDraft forgets the crash copy: the draft was sent, saved or discarded.
func (c *Composer) closeDraft() {
	if c.draft == nil {
		return
	}
	if err := c.draft.Remove(); err != nil {
		log.Warnf("could not remove draft %s: %v", c.draft.Dir, err)
	}
	c.draft = nil
	ui.Invalidate()
}
