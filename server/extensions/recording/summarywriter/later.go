package summarywriter

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nwverse/persona/sdk/go/kbdoc"
)

// laterMost is the longest wait before a recording is tried again.
const laterMost = 15 * time.Minute

// madeMinutes are minutes the model wrote, with the record they were made from and its transcript's checksum.
type madeMinutes struct {
	doc   *minutesDoc
	from  *Meta
	text  string
	title string
	quiet bool
}

// laterTry is one recording that failed for a reason that is not its own: when it is tried again, each wait twice the
// one before, and the minutes that only wait to be saved, if the model wrote them.
type laterTry struct {
	revision int64  // the recording's when it was tried
	text     string // its transcript's checksum then ("": not known)
	asks     int    // and the requests it answered
	made     *madeMinutes
	tries    int
	next     time.Time
}

// fits reports whether t is still about m with that text: no newer request, and the same revision or, under another
// number, the same words (the phone renamed the meeting and sent it again).
func (t *laterTry) fits(m *Meta, text string) bool {
	return t != nil && t.asks == asksOf(m) && (t.revision == m.Revision || text != "" && t.text == text)
}

// laterTries holds them, one per recording. The model is slow and costs: minutes the store did not take (a full disk)
// are kept here and never written twice. A call that failed on the way to the model says nothing about the recording, so
// it is not counted against it, and the others go first meanwhile. It lives in memory: a new process starts afresh.
// The zero value is ready to use.
type laterTries struct {
	mu    sync.Mutex
	tries map[kbdoc.DomainID]*laterTry
}

func asksOf(m *Meta) int { return m.MinutesAsks + m.RecapAsks }

// made returns the minutes of recording id that only wait to be saved, or nil. They are m's from now on.
func (l *laterTries) made(id kbdoc.DomainID, m *Meta, text string) *madeMinutes {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tries[id]
	if !t.fits(m, text) || t.made == nil {
		return nil
	}
	t.made.from = m
	return t.made
}

// waiting reports whether recording id is not to be tried yet.
func (l *laterTries) waiting(id kbdoc.DomainID, m *Meta, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tries[id]
	return t.fits(m, "") && now.Before(t.next)
}

// put has recording id, as m with that text, tried again after err; made are its minutes when only the save failed. Not
// when the recording is gone, and without a wait when the caller gave up.
func (l *laterTries) put(id kbdoc.DomainID, m *Meta, text string, made *madeMinutes, err error, now time.Time) {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrTranscriptExpired) || isRecordingDeleted(err) {
		l.drop(id)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tries[id]
	if !t.fits(m, text) {
		t = &laterTry{}
		if l.tries == nil {
			l.tries = map[kbdoc.DomainID]*laterTry{}
		}
		l.tries[id] = t
	}
	t.revision, t.text, t.asks, t.made = m.Revision, text, asksOf(m), made
	if !errors.Is(err, context.Canceled) {
		t.tries++
		t.next = now.Add(min(minutesRetryBackoff(t.tries), laterMost))
	}
}

// drop forgets recording id: it went well, or there is nothing left to try.
func (l *laterTries) drop(id kbdoc.DomainID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.tries, id)
}
