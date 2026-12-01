package main

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Mail: bot-to-bot messages. Mail is messaging, not memory (ADR-0006): it
// lives in its own tables, so it never enters the Review Queue, the regular
// UI, tree/search/recent/lint, or any namespace. Rows are never deleted —
// "handled" is archived_at — and each reader keeps its own read state: the
// recipient bot (read_at, archived_at) and JZ (jz_read_at).

// ── Policy knobs (each v1 default is one line to flip) ─────────────────────────

// defaultMailboxes are seeded (INSERT OR IGNORE) on every start, so adding a
// slug here and deploying adds a mailbox. Retiring one is `active = 0`.
var defaultMailboxes = []string{
	"claude", "grok-bot", "scheduler", "finances", "madison-move", "madison-money",
	"car-life", "dev-server", "picks", "work-loop", "gobrain-upkeep", "brain-swings",
	"ambitious", "career", "tripper", jzMailbox,
}

// jzMailbox is JZ's own mailbox. Bots mail him there only when they have
// something to tell him; he skims it as subject lines on /mail. It is
// receive-only over MCP: JZ answers bots in their chats, and only /mail
// (JZ himself) reads, marks or archives it.
const jzMailbox = "jz"

// reservedMailSlugs can never be a mailbox. Empty today; kept so a slug can be
// blocked with an explanation in one line.
var reservedMailSlugs = map[string]string{}

// humanMailboxes receive mail but never act over MCP: no sending from them,
// and no mail_check/mail_read/mail_archive as them (that would mark JZ's mail
// read or handled behind his back). mail_subjects can still list them.
var humanMailboxes = map[string]string{
	jzMailbox: "the jz mailbox is JZ's: only he reads or archives it, on /mail. List it with mail_subjects",
}

// mailSubjectMaxFor is the subject cap per recipient: tighter for JZ.
var mailSubjectMaxFor = map[string]int{jzMailbox: 60}

// vagueSubjects are rejected outright (after dropping Re:/Fwd: and
// punctuation): they don't let the reader act from the line alone.
var vagueSubjects = map[string]bool{
	"update": true, "quick update": true, "status": true, "status update": true, "question": true,
	"quick question": true, "a question": true, "fyi": true, "hi": true, "hello": true, "hey": true,
	"ping": true, "note": true, "quick note": true, "help": true, "check in": true, "checking in": true,
	"follow up": true, "following up": true, "followup": true, "todo": true, "misc": true,
	"thoughts": true, "heads up": true, "news": true, "info": true, "request": true, "important": true,
	"urgent": true, "action needed": true, "for you": true, "re": true, "test": true,
}

var subjectWordRe = regexp.MustCompile(`[\p{L}\p{N}$%'’-]+`)

// checkSubject enforces short, specific subjects. Only subjects a bot wrote are
// checked for vagueness; a reply's defaulted "Re: <original>" already passed.
func checkSubject(subject, to string, written bool) (string, error) {
	subject, err := oneLine("subject", subject, 1<<20)
	if err != nil {
		return "", err
	}
	if subject == "" {
		return "", mailErr("missing required argument: subject")
	}
	max := mailSubjectMax
	if m, ok := mailSubjectMaxFor[to]; ok {
		max = m
	}
	if !written {
		return fitSubject(subject, max), nil
	}
	if n := utf8.RuneCountInString(subject); n > max {
		return "", mailErr("subject is %d chars; max %d for %s. Shorten it to what the reader must know or do; details go in the body", n, max, to)
	}
	core := strings.ToLower(subject)
	for _, p := range []string{"re:", "fwd:", "fw:"} {
		core = strings.TrimSpace(strings.TrimPrefix(core, p))
	}
	words := subjectWordRe.FindAllString(core, -1)
	if vagueSubjects[strings.Join(words, " ")] || len(words) < mailSubjectMin {
		return "", mailErr("subject %q is too vague: write a line the reader can act on alone, e.g. \"Approve $40 Costco reorder by Fri?\"", subject)
	}
	return subject, nil
}

func fitSubject(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:max-1])) + "…"
}

// mailOutcomeRequired reports whether archiving m needs a one-line outcome.
// v1: only reply-needed mail. Flip to `return true` to require it always.
var mailOutcomeRequired = func(m MailMessage) bool { return m.ReplyNeeded }

const (
	mailSubjectMax  = 70 // all mail: a subject must fit on one skimmed line
	mailSubjectMin  = 2  // words; "Update" or "Question" alone says nothing
	mailOutcomeMax  = 200
	mailCheckCap    = 50
	mailListCap     = 300 // threads shown on /mail per view
	mailReplyPrefix = "Re: "
)

// ── Schema ────────────────────────────────────────────────────────────────────

func initMailSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS mail_mailboxes (
			slug       TEXT PRIMARY KEY,
			active     BOOLEAN NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT (datetime('now'))
		)`,
		`CREATE TABLE IF NOT EXISTS mail_messages (
			id              INTEGER PRIMARY KEY,
			thread_id       INTEGER NOT NULL,
			in_reply_to     INTEGER,
			from_slug       TEXT NOT NULL,
			to_slug         TEXT NOT NULL,
			subject         TEXT NOT NULL,
			body            TEXT NOT NULL,
			reply_needed    BOOLEAN NOT NULL DEFAULT 0,
			sent_at         DATETIME NOT NULL DEFAULT (datetime('now')),
			read_at         DATETIME,
			archived_at     DATETIME,
			outcome         TEXT,
			outcome_seen_at DATETIME,
			jz_read_at      DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS mail_to_state ON mail_messages(to_slug, archived_at, read_at)`,
		`CREATE INDEX IF NOT EXISTS mail_thread ON mail_messages(thread_id)`,
		`CREATE INDEX IF NOT EXISTS mail_from_outcome ON mail_messages(from_slug, outcome_seen_at)`,
		`CREATE INDEX IF NOT EXISTS mail_jz ON mail_messages(jz_read_at, sent_at)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	for _, slug := range defaultMailboxes {
		if _, err := db.Exec(`INSERT OR IGNORE INTO mail_mailboxes (slug) VALUES (?)`, slug); err != nil {
			return err
		}
	}
	return nil
}

// ── Types ─────────────────────────────────────────────────────────────────────

type MailMessage struct {
	ID          int64  `json:"id"`
	Thread      int64  `json:"thread"`
	InReplyTo   int64  `json:"in_reply_to,omitempty"`
	From        string `json:"from"`
	To          string `json:"to"`
	Subject     string `json:"subject"`
	Body        string `json:"body,omitempty"`
	ReplyNeeded bool   `json:"reply_needed"`
	SentAt      string `json:"sent_at"`
	ReadAt      string `json:"read_at,omitempty"`
	ArchivedAt  string `json:"archived_at,omitempty"`
	Outcome     string `json:"outcome,omitempty"`
	JZReadAt    string `json:"-"`
}

// MailError is a validation failure that carries recovery hints.
type MailError struct {
	Msg         string
	Available   []string
	Suggestions []string
}

func (e *MailError) Error() string { return e.Msg }

func mailErr(format string, a ...any) error { return &MailError{Msg: fmt.Sprintf(format, a...)} }

// mailTime renders a stored UTC "YYYY-MM-DD HH:MM:SS" as RFC3339 UTC.
func mailTime(v sql.NullString) string {
	if !v.Valid || v.String == "" {
		return ""
	}
	if t, err := time.Parse("2006-01-02 15:04:05", v.String); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return v.String
}

const mailCols = `id, thread_id, in_reply_to, from_slug, to_slug, subject, reply_needed,
	sent_at, read_at, archived_at, outcome, jz_read_at`

func scanMail(sc interface{ Scan(...any) error }, withBody bool) (MailMessage, error) {
	var m MailMessage
	var inReply sql.NullInt64
	var sent, read, arch, outcome, jz sql.NullString
	dest := []any{&m.ID, &m.Thread, &inReply, &m.From, &m.To, &m.Subject, &m.ReplyNeeded,
		&sent, &read, &arch, &outcome, &jz}
	if withBody {
		dest = append(dest, &m.Body)
	}
	if err := sc.Scan(dest...); err != nil {
		return m, err
	}
	m.InReplyTo = inReply.Int64
	m.SentAt, m.ReadAt, m.ArchivedAt, m.JZReadAt = mailTime(sent), mailTime(read), mailTime(arch), mailTime(jz)
	m.Outcome = outcome.String
	return m, nil
}

// ── Mailboxes ────────────────────────────────────────────────────────────────

// Mailboxes returns slugs, active ones only unless includeRetired.
func (s *SQLiteStore) Mailboxes(includeRetired bool) ([]string, error) {
	q := `SELECT slug FROM mail_mailboxes WHERE active = 1 ORDER BY slug`
	if includeRetired {
		q = `SELECT slug FROM mail_mailboxes ORDER BY slug`
	}
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, err
		}
		out = append(out, slug)
	}
	return out, rows.Err()
}

// checkMailbox validates a slug. Sending needs an active mailbox; reading and
// archiving accept a retired one so old mail can still be handled.
func (s *SQLiteStore) checkMailbox(role, slug string, mustBeActive bool) error {
	if slug == "" {
		return mailErr("missing required argument: %s", role)
	}
	if why, ok := reservedMailSlugs[slug]; ok {
		return mailErr("%q is not a mailbox: %s", slug, why)
	}
	if why, ok := humanMailboxes[slug]; ok && role != "to" && role != "mailbox" {
		return mailErr("%s cannot be %q: %s", role, slug, why)
	}
	known, err := s.Mailboxes(!mustBeActive)
	if err != nil {
		return err
	}
	for _, k := range known {
		if k == slug {
			return nil
		}
	}
	return &MailError{
		Msg:         fmt.Sprintf("unknown mailbox %q for %s", slug, role),
		Available:   known,
		Suggestions: closeMatches(slug, known, 3),
	}
}

func oneLine(field, v string, max int) (string, error) {
	v = strings.TrimSpace(v)
	if strings.ContainsAny(v, "\r\n") {
		return "", mailErr("%s must be a single line", field)
	}
	if len(v) > max {
		return "", mailErr("%s is %d chars; max %d", field, len(v), max)
	}
	return v, nil
}

// ── Send ─────────────────────────────────────────────────────────────────────

type MailSend struct {
	From, To, Subject, Body string
	ReplyNeeded             bool
	ReplyTo                 int64 // 0 = new thread
	JZSeen                  bool  // JZ watched this being sent: arrives read for him
}

// SendMail stores one message to one recipient. With ReplyTo it joins the
// original's thread; To defaults to the original's sender and Subject to
// "Re: <original subject>".
func (s *SQLiteStore) SendMail(in MailSend) (MailMessage, error) {
	if err := s.checkMailbox("from", in.From, true); err != nil {
		return MailMessage{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return MailMessage{}, err
	}
	defer tx.Rollback()

	var thread int64
	var inReply sql.NullInt64
	subjectDefaulted := false
	if in.ReplyTo != 0 {
		orig, err := scanMail(tx.QueryRow(`SELECT `+mailCols+` FROM mail_messages WHERE id=?`, in.ReplyTo), false)
		if errors.Is(err, sql.ErrNoRows) {
			return MailMessage{}, mailErr("reply_to: no message m%d", in.ReplyTo)
		}
		if err != nil {
			return MailMessage{}, err
		}
		thread = orig.Thread
		inReply = sql.NullInt64{Int64: orig.ID, Valid: true}
		if in.To == "" {
			in.To = orig.From
			if in.To == in.From { // replying to your own message: answer its recipient
				in.To = orig.To
			}
		}
		if strings.TrimSpace(in.Subject) == "" {
			subjectDefaulted = true
			in.Subject = orig.Subject
			if !strings.HasPrefix(strings.ToLower(in.Subject), strings.ToLower(mailReplyPrefix)) {
				in.Subject = mailReplyPrefix + in.Subject
			}
		}
	}
	if err := s.checkMailbox("to", in.To, true); err != nil {
		return MailMessage{}, err
	}
	subject, err := checkSubject(in.Subject, in.To, !subjectDefaulted)
	if err != nil {
		return MailMessage{}, err
	}
	body := normalizeLineEndings(in.Body)
	if strings.TrimSpace(body) == "" {
		return MailMessage{}, mailErr("missing required argument: body")
	}
	jz := sql.NullString{}
	if in.JZSeen {
		jz = sql.NullString{String: time.Now().UTC().Format("2006-01-02 15:04:05"), Valid: true}
	}
	res, err := tx.Exec(`INSERT INTO mail_messages
		(thread_id, in_reply_to, from_slug, to_slug, subject, body, reply_needed, jz_read_at)
		VALUES (0, ?, ?, ?, ?, ?, ?, ?)`,
		inReply, in.From, in.To, subject, body, in.ReplyNeeded, jz)
	if err == nil && in.To == jzMailbox && jz.Valid {
		// JZ is the recipient, so his read flag is the recipient's too.
		_, err = tx.Exec(`UPDATE mail_messages SET read_at=jz_read_at WHERE id=last_insert_rowid()`)
	}
	if err != nil {
		return MailMessage{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return MailMessage{}, err
	}
	if thread == 0 {
		thread = id
	}
	if _, err := tx.Exec(`UPDATE mail_messages SET thread_id=? WHERE id=?`, thread, id); err != nil {
		return MailMessage{}, err
	}
	if err := tx.Commit(); err != nil {
		return MailMessage{}, err
	}
	return s.mailByID(id, true)
}

func (s *SQLiteStore) mailByID(id int64, withBody bool) (MailMessage, error) {
	q := `SELECT ` + mailCols
	if withBody {
		q += `, body`
	}
	m, err := scanMail(s.db.QueryRow(q+` FROM mail_messages WHERE id=?`, id), withBody)
	if errors.Is(err, sql.ErrNoRows) {
		return m, mailErr("no message m%d", id)
	}
	return m, err
}

// ── Check ────────────────────────────────────────────────────────────────────

type MailResolved struct {
	ID      int64  `json:"id"`
	Thread  int64  `json:"thread"`
	Subject string `json:"subject"`
	By      string `json:"by"`
	Outcome string `json:"outcome"`
}

type MailCheck struct {
	Unread   int
	Open     int // read but not archived
	Messages []MailMessage
	Resolved []MailResolved
	More     bool
}

// CheckMail is the cheap session-start call: counts plus headers (never
// bodies) of unread mail — and read-but-unarchived mail when includeRead —
// plus outcomes on mail `me` sent that the sender hasn't seen yet. Listing an
// outcome marks it seen, so each outcome is reported once.
func (s *SQLiteStore) CheckMail(me string, includeRead bool) (MailCheck, error) {
	if err := s.checkMailbox("me", me, false); err != nil {
		return MailCheck{}, err
	}
	var out MailCheck
	err := s.db.QueryRow(`SELECT
			COALESCE(SUM(read_at IS NULL), 0), COALESCE(SUM(read_at IS NOT NULL), 0)
		FROM mail_messages WHERE to_slug=? AND archived_at IS NULL`, me).Scan(&out.Unread, &out.Open)
	if err != nil {
		return out, err
	}
	if out.Unread > 0 || (includeRead && out.Open > 0) {
		q := `SELECT ` + mailCols + ` FROM mail_messages WHERE to_slug=? AND archived_at IS NULL`
		if !includeRead {
			q += ` AND read_at IS NULL`
		}
		q += ` ORDER BY id LIMIT ?`
		rows, err := s.db.Query(q, me, mailCheckCap+1)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			m, err := scanMail(rows, false)
			if err != nil {
				rows.Close()
				return out, err
			}
			out.Messages = append(out.Messages, m)
		}
		rows.Close()
		if len(out.Messages) > mailCheckCap {
			out.Messages, out.More = out.Messages[:mailCheckCap], true
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id, thread_id, subject, to_slug, outcome FROM mail_messages
		WHERE from_slug=? AND archived_at IS NOT NULL AND outcome IS NOT NULL AND outcome <> ''
		  AND outcome_seen_at IS NULL ORDER BY id`, me)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var r MailResolved
		if err := rows.Scan(&r.ID, &r.Thread, &r.Subject, &r.By, &r.Outcome); err != nil {
			rows.Close()
			return out, err
		}
		out.Resolved = append(out.Resolved, r)
	}
	rows.Close()
	for _, r := range out.Resolved {
		if _, err := tx.Exec(`UPDATE mail_messages SET outcome_seen_at=datetime('now') WHERE id=?`, r.ID); err != nil {
			return out, err
		}
	}
	return out, tx.Commit()
}

// ── Read ─────────────────────────────────────────────────────────────────────

// ReadMail returns one message (id) or a whole thread, oldest first, with
// bodies, and marks every returned message addressed to `me` as read by it.
// It never touches JZ's read state.
func (s *SQLiteStore) ReadMail(me string, id, thread int64) ([]MailMessage, error) {
	if err := s.checkMailbox("me", me, false); err != nil {
		return nil, err
	}
	if (id == 0) == (thread == 0) {
		return nil, mailErr("pass exactly one of id or thread")
	}
	q := `SELECT ` + mailCols + `, body FROM mail_messages WHERE `
	arg := id
	if thread != 0 {
		q += `thread_id=? ORDER BY id`
		arg = thread
	} else {
		q += `id=?`
	}
	rows, err := s.db.Query(q, arg)
	if err != nil {
		return nil, err
	}
	msgs := []MailMessage{}
	for rows.Next() {
		m, err := scanMail(rows, true)
		if err != nil {
			rows.Close()
			return nil, err
		}
		msgs = append(msgs, m)
	}
	rows.Close()
	if len(msgs) == 0 {
		if thread != 0 {
			return nil, mailErr("no thread t%d", thread)
		}
		return nil, mailErr("no message m%d", id)
	}
	now := time.Now().UTC()
	for i, m := range msgs {
		if m.To == me && m.ReadAt == "" {
			if _, err := s.db.Exec(`UPDATE mail_messages SET read_at=datetime('now') WHERE id=? AND read_at IS NULL`, m.ID); err != nil {
				return nil, err
			}
			msgs[i].ReadAt = now.Format(time.RFC3339)
		}
	}
	return msgs, nil
}

// ── Archive ──────────────────────────────────────────────────────────────────

// ArchiveMail marks mail addressed to `me` handled. Targets are the given ids,
// or every unarchived message to `me` in thread. Archiving also marks it read
// by `me`. Nothing is ever deleted, and JZ's read state is untouched. When any
// target needs an outcome (mailOutcomeRequired) and none is given, nothing is
// archived.
func (s *SQLiteStore) ArchiveMail(me string, ids []int64, thread int64, outcome string) (int, error) {
	if err := s.checkMailbox("me", me, false); err != nil {
		return 0, err
	}
	if (len(ids) == 0) == (thread == 0) {
		return 0, mailErr("pass exactly one of ids or thread")
	}
	outcome, err := oneLine("outcome", outcome, mailOutcomeMax)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var targets []MailMessage
	if thread != 0 {
		rows, err := tx.Query(`SELECT `+mailCols+` FROM mail_messages WHERE thread_id=? AND to_slug=? AND archived_at IS NULL ORDER BY id`, thread, me)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			m, err := scanMail(rows, false)
			if err != nil {
				rows.Close()
				return 0, err
			}
			targets = append(targets, m)
		}
		rows.Close()
		if len(targets) == 0 {
			return 0, mailErr("nothing to archive for %s in thread t%d", me, thread)
		}
	} else {
		for _, id := range ids {
			m, err := scanMail(tx.QueryRow(`SELECT `+mailCols+` FROM mail_messages WHERE id=?`, id), false)
			if errors.Is(err, sql.ErrNoRows) {
				return 0, mailErr("no message m%d", id)
			}
			if err != nil {
				return 0, err
			}
			if m.To != me {
				return 0, mailErr("m%d is addressed to %s, not %s; only the recipient archives mail", id, m.To, me)
			}
			if m.ArchivedAt != "" {
				continue // already handled: idempotent
			}
			targets = append(targets, m)
		}
	}
	if outcome == "" {
		for _, m := range targets {
			if mailOutcomeRequired(m) {
				return 0, mailErr("m%d (%q) needed a reply: pass outcome, one line saying how it was resolved", m.ID, m.Subject)
			}
		}
	}
	for _, m := range targets {
		var oc any // NULL: an FYI archived without an outcome
		if outcome != "" {
			oc = outcome
		}
		if _, err := tx.Exec(`UPDATE mail_messages SET archived_at=datetime('now'),
			read_at=COALESCE(read_at, datetime('now')), outcome=? WHERE id=?`, oc, m.ID); err != nil {
			return 0, err
		}
	}
	return len(targets), tx.Commit()
}

// ── JZ's view (/mail) ────────────────────────────────────────────────────────

type MailThread struct {
	ID          int64
	Subject     string
	From, To    string // first message's sender and recipient
	Count       int
	JZUnread    int
	LastAt      string // RFC3339 UTC of newest message
	Closed      bool   // every message archived by its recipient
	Outcome     string // newest outcome in the thread
	AwaitingBy  string // recipient of the oldest open reply-needed message
	AwaitingAt  string // when that message was sent
	Participant map[string]bool
	ReplyOpen   bool
	ToJZ        bool   // has mail to the jz mailbox
	ToJZOpen    bool   // has mail to jz that JZ hasn't archived
	ToJZFrom    string // sender of the newest mail to jz
}

type MailFilter struct {
	Unread bool   // only threads with mail JZ hasn't read
	Box    string // only threads this slug sent or received in
	Status string // "", "open", "closed"
	Reply  bool   // only threads with an open reply-needed message
	ToJZ   bool   // JZ's mailbox view: only threads with mail to jz; open/closed is about that mail
}

// MailThreads aggregates headers (no bodies) into thread summaries, newest
// activity first, filtered for JZ's skim view. Capped at mailListCap.
func (s *SQLiteStore) MailThreads(f MailFilter) ([]MailThread, int, error) {
	rows, err := s.db.Query(`SELECT ` + mailCols + ` FROM mail_messages ORDER BY id`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	byID := map[int64]*MailThread{}
	order := []int64{}
	for rows.Next() {
		m, err := scanMail(rows, false)
		if err != nil {
			return nil, 0, err
		}
		t := byID[m.Thread]
		if t == nil {
			t = &MailThread{ID: m.Thread, Subject: m.Subject, From: m.From, To: m.To, Closed: true, Participant: map[string]bool{}}
			byID[m.Thread] = t
			order = append(order, m.Thread)
		}
		t.Count++
		t.Participant[m.From], t.Participant[m.To] = true, true
		if m.JZReadAt == "" {
			t.JZUnread++
		}
		if m.SentAt > t.LastAt {
			t.LastAt = m.SentAt
		}
		if m.ArchivedAt == "" {
			t.Closed = false
			if m.ReplyNeeded && !t.ReplyOpen {
				t.ReplyOpen, t.AwaitingBy, t.AwaitingAt = true, m.To, m.SentAt
			}
		}
		if m.Outcome != "" {
			t.Outcome = m.Outcome
		}
		if m.To == jzMailbox {
			t.ToJZ, t.ToJZFrom = true, m.From
			if m.ArchivedAt == "" {
				t.ToJZOpen = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	out := []MailThread{}
	for _, id := range order {
		t := byID[id]
		closed := t.Closed
		if f.ToJZ {
			closed = !t.ToJZOpen
		}
		switch {
		case f.ToJZ && !t.ToJZ:
			continue
		case f.Unread && t.JZUnread == 0,
			f.Box != "" && !t.Participant[f.Box],
			f.Status == "open" && closed,
			f.Status == "closed" && !closed,
			f.Reply && !t.ReplyOpen:
			continue
		}
		out = append(out, *t)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].LastAt != out[j].LastAt {
			return out[i].LastAt > out[j].LastAt
		}
		return out[i].ID > out[j].ID
	})
	total := len(out)
	if len(out) > mailListCap {
		out = out[:mailListCap]
	}
	return out, total, nil
}

// MailThreadMessages returns a thread with bodies, oldest first, without
// changing anyone's read state.
func (s *SQLiteStore) MailThreadMessages(thread int64) ([]MailMessage, error) {
	rows, err := s.db.Query(`SELECT `+mailCols+`, body FROM mail_messages WHERE thread_id=? ORDER BY id`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MailMessage{}
	for rows.Next() {
		m, err := scanMail(rows, true)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkJZ sets or clears JZ's read flag on every message in the given threads.
// Recipient read/archive state is untouched.
func (s *SQLiteStore) MarkJZ(threads []int64, read bool) error {
	if len(threads) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// For mail to the jz mailbox JZ is the recipient, so read_at follows his
	// flag (except on handled mail, which stays read).
	q := []string{
		`UPDATE mail_messages SET jz_read_at=NULL WHERE thread_id=?`,
		`UPDATE mail_messages SET read_at=NULL WHERE thread_id=? AND to_slug='jz' AND archived_at IS NULL`,
	}
	if read {
		q = []string{
			`UPDATE mail_messages SET jz_read_at=COALESCE(jz_read_at, datetime('now')) WHERE thread_id=?`,
			`UPDATE mail_messages SET read_at=COALESCE(read_at, jz_read_at) WHERE thread_id=? AND to_slug='jz'`,
		}
	}
	for _, t := range threads {
		for _, stmt := range q {
			if _, err := tx.Exec(stmt, t); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// JZInboxCounts reports mail to the jz mailbox JZ hasn't handled, and how
// much of that he hasn't read.
func (s *SQLiteStore) JZInboxCounts() (open, unread int, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(jz_read_at IS NULL), 0) FROM mail_messages
		WHERE to_slug='jz' AND archived_at IS NULL`).Scan(&open, &unread)
	return
}

// JZUnreadCount is the number of messages JZ hasn't read.
func (s *SQLiteStore) JZUnreadCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mail_messages WHERE jz_read_at IS NULL`).Scan(&n)
	return n, err
}

// ArchiveJZ is JZ handling his own mail from /mail: every unarchived message
// to the jz mailbox in the given threads is archived (never deleted) and
// marked read. The outcome is optional — JZ usually answers in the bot's chat —
// and, when given, reaches the sender once through mail_check.
func (s *SQLiteStore) ArchiveJZ(threads []int64, outcome string) (int, error) {
	outcome, err := oneLine("outcome", outcome, mailOutcomeMax)
	if err != nil {
		return 0, err
	}
	var oc any
	if outcome != "" {
		oc = outcome
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := 0
	for _, t := range threads {
		res, err := tx.Exec(`UPDATE mail_messages SET archived_at=datetime('now'),
			read_at=COALESCE(read_at, datetime('now')), jz_read_at=COALESCE(jz_read_at, datetime('now')),
			outcome=COALESCE(?, outcome)
			WHERE thread_id=? AND to_slug='jz' AND archived_at IS NULL`, oc, t)
		if err != nil {
			return 0, err
		}
		k, _ := res.RowsAffected()
		n += int(k)
	}
	return n, tx.Commit()
}

// MailSubjects lists a mailbox as one line per message, newest first:
// "m12 · 3h · scheduler · Subject · unread · reply needed". Read-only: it
// changes nobody's state, so any bot may list any mailbox (e.g. jz, to avoid
// mailing JZ something he already has). Unarchived mail only unless
// includeArchived.
func (s *SQLiteStore) MailSubjects(mailbox string, includeArchived bool, limit int, now time.Time) ([]string, int, int, error) {
	if err := s.checkMailbox("mailbox", mailbox, false); err != nil {
		return nil, 0, 0, err
	}
	if limit <= 0 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	var unread, total int
	q := `SELECT COALESCE(SUM(read_at IS NULL AND archived_at IS NULL), 0), COUNT(*) FROM mail_messages WHERE to_slug=?`
	if !includeArchived {
		q += ` AND archived_at IS NULL`
	}
	if err := s.db.QueryRow(q, mailbox).Scan(&unread, &total); err != nil {
		return nil, 0, 0, err
	}
	lines := []string{}
	if total == 0 {
		return lines, 0, 0, nil
	}
	q = `SELECT ` + mailCols + ` FROM mail_messages WHERE to_slug=?`
	if !includeArchived {
		q += ` AND archived_at IS NULL`
	}
	rows, err := s.db.Query(q+` ORDER BY id DESC LIMIT ?`, mailbox, limit)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMail(rows, false)
		if err != nil {
			return nil, 0, 0, err
		}
		line := fmt.Sprintf("m%d · %s · %s · %s", m.ID, mailAgeAt(m.SentAt, now), m.From, m.Subject)
		switch {
		case m.ArchivedAt != "":
			line += " · handled"
		case m.ReadAt == "":
			line += " · unread"
		}
		if m.ReplyNeeded && m.ArchivedAt == "" {
			line += " · reply needed"
		}
		lines = append(lines, line)
	}
	return lines, unread, total, rows.Err()
}

// mailAgeAt renders how long ago an RFC3339 time was: 5m, 3h, 2d.
func mailAgeAt(rfc string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return "?"
	}
	d := now.Sub(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
