//go:build notmuch
// +build notmuch

package notmuch

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"git.sr.ht/~rjarry/aerc/lib/log"
	"git.sr.ht/~rjarry/aerc/worker/types"
)

func (w *worker) handleNotmuchEvent() error {
	err := w.db.Connect()
	if err != nil {
		return err
	}
	defer w.db.Close()
	err = w.updateDirCounts()
	if err != nil {
		return err
	}
	err = w.updateChangedMessages()
	if err != nil {
		return err
	}
	w.emitLabelList()
	return nil
}

// dirCount is a request to count the messages in a folder.
type dirCount struct {
	name  string
	query string
}

// updateDirCounts counts the messages in the open folder and schedules the
// other folders. There may be more than a hundred of them, they must not delay
// what the user is waiting for.
func (w *worker) updateDirCounts() error {
	var counts []dirCount
	if w.store != nil {
		folders, err := w.store.FolderMap()
		if err != nil {
			w.w.Errorf("failed listing directories: %v", err)
			return err
		}
		for name := range folders {
			folder := filepath.Join(w.maildirAccountPath, name)
			query := fmt.Sprintf("folder:%s", strconv.Quote(folder))
			counts = append(counts, dirCount{name, query})
		}
	}
	for name, query := range w.nameQueryMap {
		counts = append(counts, dirCount{name, query})
	}
	for name, query := range w.dynamicNameQueryMap {
		counts = append(counts, dirCount{name, query})
	}

	w.pendingCounts = nil
	for _, c := range counts {
		if c.name != w.currentQueryName {
			w.pendingCounts = append(w.pendingCounts, c)
			continue
		}
		w.w.PostMessage(&types.DirectoryInfo{
			Info:    w.getDirectoryInfo(c.name, c.query),
			Refetch: true,
		}, nil)
	}
	return nil
}

// countPendingDirs works on the scheduled folders for a short time.
func (w *worker) countPendingDirs() {
	err := w.db.Connect()
	if err != nil {
		w.w.Errorf("cannot count messages: %v", err)
		w.pendingCounts = nil
		return
	}
	defer w.db.Close()
	start := time.Now()
	for len(w.pendingCounts) > 0 && time.Since(start) < 20*time.Millisecond {
		query := w.pendingCounts[0].query
		info := w.getDirectoryInfo("", query)
		// several folders may share one query
		w.pendingCounts = slices.DeleteFunc(w.pendingCounts, func(c dirCount) bool {
			if c.query != query {
				return false
			}
			named := *info
			named.Name = c.name
			w.w.PostMessage(&types.DirectoryInfo{Info: &named}, nil)
			return true
		})
	}
}

func (w *worker) updateChangedMessages() error {
	newState := w.db.State()
	if newState == w.state {
		return nil
	}
	w.w.Logger.Debugf("State change: %d to %d", w.state, newState)
	query := fmt.Sprintf("lastmod:%d..%d and (%s)", w.state, newState, w.query)
	uids, err := w.uidsFromQuery(context.TODO(), query)
	if err != nil {
		return fmt.Errorf("Couldn't get updates messages: %w", err)
	}
	for _, uid := range uids {
		m, err := w.msgFromUid(uid)
		if err != nil {
			log.Errorf("%s", err)
			continue
		}
		err = w.emitMessageInfo(m, nil)
		if err != nil {
			log.Errorf("%s", err)
		}
	}
	w.state = newState
	return nil
}
