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
	"sync"
	"time"

	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
	"golang.org/x/sys/unix"

	"git.sr.ht/~rjarry/aerc/commands/mode"
	"git.sr.ht/~rjarry/aerc/lib"
	"git.sr.ht/~rjarry/aerc/lib/log"
	"git.sr.ht/~rjarry/aerc/lib/send"
	"git.sr.ht/~rjarry/aerc/lib/spool"
	"git.sr.ht/~rjarry/aerc/lib/ui"
	"git.sr.ht/~rjarry/aerc/models"
	"git.sr.ht/~rjarry/aerc/worker/types"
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

	// What becomes of these messages when this one is sent or, for a stored
	// draft that this one continues, also when it is postponed.
	Answers, Forwards, Resumes models.UID `json:",omitempty"`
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
		Answers: c.answers, Forwards: c.forwards, Resumes: c.resumes,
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
	c.checkDraftIsWritable()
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

const draftCheckInterval = time.Second

// checkDraftIsWritable finds out that the disk is full or read-only. The editor
// saves while the user types, but nobody would see it fail.
func (c *Composer) checkDraftIsWritable() {
	if c.draftFailed {
		return
	}
	if wait := draftCheckInterval - time.Since(c.draftChecked); wait > 0 {
		if c.draftTimer == nil {
			c.draftTimer = time.AfterFunc(wait, ui.Invalidate)
		}
		return
	}
	c.draftChecked, c.draftTimer = time.Now(), nil
	err := c.draft.Write("check", make([]byte, 4096))
	if err == nil {
		err = unix.Access(c.email.Name(), unix.W_OK)
	}
	if err != nil {
		c.draftFailed = true
		// Only the beginning is visible below an editor.
		var path *os.PathError
		if errors.As(err, &path) {
			err = path.Err
		}
		PushNotice(fmt.Sprintf("What you type is NOT saved any more (%v). "+
			"Save it elsewhere before you close aerc.", err))
	}
}

// SetSending records that delivery started, so that a draft recovered after a
// crash is not mistaken for one that was never sent.
func (c *Composer) SetSending(sending bool) {
	c.sending = sending
	c.saveDraft()
}

// MaybeSent tells that an earlier attempt to send this mail ended in a way that
// leaves open whether it arrived.
func (c *Composer) MaybeSent() bool {
	return c.sending
}

// SetAnswers, SetForwards and SetResumes record what the mail is about for the
// case that aerc is killed. OnClose callbacks do not survive that.
func (c *Composer) SetAnswers(uid models.UID)  { c.setOrigin(&c.answers, uid) }
func (c *Composer) SetForwards(uid models.UID) { c.setOrigin(&c.forwards, uid) }
func (c *Composer) SetResumes(uid models.UID)  { c.setOrigin(&c.resumes, uid) }

func (c *Composer) setOrigin(field *models.UID, uid models.UID) {
	*field = uid
	if field == &c.resumes {
		openDrafts.add(c)
	}
	if c.pristineState == c.savedDraft {
		c.pristineState = "" // the user has not changed anything yet
	}
	c.saveDraft()
}

// openDrafts finds the composer that continues a stored draft. Two of them would
// each send the mail, or store their own version of it.
var openDrafts = draftSet{open: make(map[draftKey]*Composer)}

type draftKey struct {
	account string
	uid     models.UID
}

type draftSet struct {
	sync.Mutex // a composer is closed by the goroutine that sent it
	open       map[draftKey]*Composer
}

func (s *draftSet) add(c *Composer) {
	if c.resumes == "" {
		return
	}
	s.Lock()
	defer s.Unlock()
	s.open[draftKey{c.acct.Name(), c.resumes}] = c
}

func (s *draftSet) remove(c *Composer) {
	s.Lock()
	defer s.Unlock()
	key := draftKey{c.acct.Name(), c.resumes}
	if s.open[key] == c {
		delete(s.open, key)
	}
}

// SelectDraft goes to the tab where a stored draft is already open, also if it
// was recovered after a crash. It returns false if there is none, and an error
// if the draft is on its way out.
func SelectDraft(acct *AccountView, uid models.UID) (bool, error) {
	openDrafts.Lock()
	c := openDrafts.open[draftKey{acct.Name(), uid}]
	openDrafts.Unlock()
	if c == nil {
		return false, nil
	}
	for i := 0; ; i++ {
		switch tab := aerc.tabs.Get(i); {
		case tab == nil:
			return true, errors.New("This draft is just being sent or saved")
		case tab.Content == ui.Drawable(c):
			aerc.SelectTabIndex(i)
			return true, nil
		}
	}
}

// settle does for a recovered mail what OnClose callbacks do otherwise.
func (s *draftState) settle(worker *types.Worker, sent bool) {
	if sent && s.Answers != "" {
		worker.PostAction(&types.AnsweredMessages{
			Answered: true, Uids: []models.UID{s.Answers},
		}, nil)
	}
	if sent && s.Forwards != "" {
		worker.PostAction(&types.ForwardedMessages{
			Forwarded: true, Uids: []models.UID{s.Forwards},
		}, nil)
	}
	if s.Resumes != "" {
		worker.PostAction(&types.DeleteMessages{
			Uids: []models.UID{s.Resumes},
		}, nil)
	}
}

const deliveryInfo = "delivery.json"

type delivery struct {
	Folders []string // that get a copy of the sent mail
}

// Deliver sends the complete message with a command. The result is recorded next
// to the draft for the case that aerc is gone by then. If that is impossible,
// nothing is sent and the error is spool.ErrNotStarted. With unrecorded, a full
// or read-only disk does not stop the mail, but the next aerc may offer the
// draft as if it was never sent: ask before.
func (c *Composer) Deliver(message []byte, folders []string, args []string, unrecorded bool) error {
	info, err := json.Marshal(&delivery{folders})
	if err != nil {
		return err
	}
	if err = c.draft.Write(deliveryInfo, info); err != nil {
		err = fmt.Errorf("%w: %w", spool.ErrNotStarted, err)
	} else {
		err = send.Run(c.draft, args, message)
	}
	if !unrecorded || !errors.Is(err, spool.ErrNotStarted) {
		return err
	}
	log.Warnf("draft %s: %v", c.draft.Dir, err)
	entry, err := spool.CreateTemp()
	if err != nil {
		return err
	}
	defer func() { _ = entry.Remove() }()
	return send.Run(entry, args, message)
}

// RecoverDrafts reopens, in background tabs on the review screen, every draft
// that a killed aerc left behind. A mail that is still being sent is dealt with
// when the result is known.
func RecoverDrafts() {
	left, busy := spool.Recover(draftKind, func(entry *spool.Entry) {
		ui.QueueFunc(func() { recoverDrafts([]*spool.Entry{entry}) })
	})
	recoverDrafts(left)
	if busy > 0 {
		PushStatus("A mail is still being sent. The result follows.", time.Minute)
	}
}

func recoverDrafts(left []*spool.Entry) {
	var subjects []string
	for _, entry := range left {
		if entry.Status() == spool.Succeeded {
			if err := finishDelivery(entry); err != nil {
				entry.Release()
				PushNotice(fmt.Sprintf("A mail was sent, but the draft is damaged: "+
					"%v. The mail is in %s", err, entry.Path("input")))
			}
			continue
		}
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
		subject := subjectOf(c.header)
		c.Tab = NewBackgroundTab(c, "Recovered: "+subject)
		switch {
		case c.MaybeSent():
			PushNotice(fmt.Sprintf("It is not known whether %q was sent. "+
				"Check Sent before you send it again. It is open in the next tab.",
				subject))
		case entry.Status() == spool.Failed:
			PushNotice(fmt.Sprintf("%q was NOT sent: %s. It is open in the next tab.",
				subject, entry.Output()))
		default:
			subjects = append(subjects, fmt.Sprintf("%q", subject))
		}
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

func subjectOf(h *mail.Header) string {
	if subject, _ := h.Text("subject"); subject != "" {
		return subject
	}
	return "(no subject)"
}

// finishDelivery does what remained to be done after the mail was sent.
func finishDelivery(entry *spool.Entry) error {
	saved, err := readDraft(entry)
	if err != nil {
		return err
	}
	header, err := saved.header()
	if err != nil {
		return err
	}
	var info delivery
	raw, err := entry.Read(deliveryInfo)
	if err == nil {
		err = json.Unmarshal(raw, &info)
	}
	if err != nil {
		return err
	}
	message, err := entry.Read("input")
	if err != nil {
		return err
	}
	acct, err := saved.account()
	if err != nil {
		return err
	}
	subject := subjectOf(header)
	copies, failed := len(info.Folders), error(nil)
	done := func() {
		if failed != nil {
			entry.Release()
			PushNotice(fmt.Sprintf("%q was sent, but the copy to %v failed: %v. "+
				"The next start tries again.", subject, info.Folders, failed))
			return
		}
		saved.settle(acct.Worker(), true)
		if err := entry.Remove(); err != nil {
			log.Warnf("draft %s: %v", entry.Dir, err)
		}
		PushNotice(fmt.Sprintf("%q was sent after aerc had stopped.", subject))
	}
	if copies == 0 {
		done()
	}
	for _, folder := range info.Folders {
		acct.Worker().PostAction(&types.CreateDirectory{Directory: folder, Quiet: true}, nil)
		acct.Worker().PostAction(&types.AppendMessage{
			Destination: folder, Flags: models.SeenFlag, Date: time.Now(),
			Reader: bytes.NewReader(message), Length: len(message),
		}, func(msg types.WorkerMessage) {
			switch msg := msg.(type) {
			case *types.Done:
			case *types.Error:
				failed = msg.Error
			default:
				return
			}
			if copies--; copies == 0 {
				done()
			}
		})
	}
	return nil
}

func readDraft(entry *spool.Entry) (*savedDraft, error) {
	raw, err := entry.Read(draftInfo)
	if err != nil {
		return nil, err
	}
	saved := new(savedDraft)
	return saved, json.Unmarshal(raw, saved)
}

func (s *draftState) account() (*AccountView, error) {
	acct, err := Account(s.Account)
	if err != nil {
		if acct = SelectedAccount(); acct == nil {
			return nil, err
		}
	}
	return acct, nil
}

func (s *draftState) header() (*mail.Header, error) {
	th, err := textproto.ReadHeader(bufio.NewReader(strings.NewReader(s.Header)))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	h := new(mail.Header)
	h.Header.Header = th
	return h, nil
}

var errPristine = errors.New("draft was never edited")

func recoverComposer(entry *spool.Entry) (*Composer, error) {
	body, err := entry.Read(draftBody)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	saved, err := readDraft(entry)
	if os.IsNotExist(err) && len(bytes.TrimSpace(body)) == 0 {
		return nil, errPristine
	} else if err != nil {
		return nil, err
	}
	state, err := json.Marshal(&saved.draftState)
	if err != nil {
		return nil, err
	}
	if digest(state) == saved.PristineState && digest(body) == saved.PristineBody {
		return nil, errPristine
	}

	acct, err := saved.account()
	if err != nil {
		return nil, err
	}
	h, err := saved.header()
	if err != nil {
		return nil, err
	}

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
		// An attempt that failed for certain says nothing about the one before.
		sending:  saved.Sending || entry.Status() == spool.Unknown,
		answers:  saved.Answers,
		forwards: saved.Forwards,
		resumes:  saved.Resumes,
	}
	c.OnClose(func(c *Composer) {
		if c.Sent() || c.Postponed() {
			saved.settle(c.worker, c.Sent())
		}
	})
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
	openDrafts.add(c)
	mode.NoQuit(mode.Draft)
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
