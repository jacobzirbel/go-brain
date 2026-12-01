package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func mailCall(t *testing.T, s *SQLiteStore, tool string, args map[string]any) any {
	t.Helper()
	res, isErr := runTool(s, tool, args)
	if isErr {
		t.Fatalf("%s %v: %+v", tool, args, res)
	}
	return res
}

func mailCallErr(t *testing.T, s *SQLiteStore, tool string, args map[string]any) errResult {
	t.Helper()
	res, isErr := runTool(s, tool, args)
	if !isErr {
		t.Fatalf("%s %v: expected error, got %+v", tool, args, res)
	}
	return res.(errResult)
}

func send(t *testing.T, s *SQLiteStore, args map[string]any) mailSendResult {
	t.Helper()
	return mailCall(t, s, "mail_send", args).(mailSendResult)
}

func check(t *testing.T, s *SQLiteStore, me string) mailCheckResult {
	t.Helper()
	return mailCall(t, s, "mail_check", map[string]any{"me": me}).(mailCheckResult)
}

func TestMail_EmptyCheckIsTiny(t *testing.T) {
	s := setupStore(t)
	raw, _ := json.Marshal(check(t, s, "gobrain-upkeep"))
	if string(raw) != `{"unread":0}` {
		t.Fatalf("empty check = %s", raw)
	}
}

func TestMail_Lifecycle(t *testing.T) {
	s := setupStore(t)
	sent := send(t, s, map[string]any{
		"from": "Scheduler", "to": "finances", "subject": "Batch time?", "body": "When should I batch your asks?", "reply_needed": true,
	})
	if sent.ID == 0 || sent.Thread != sent.ID || sent.To != "finances" {
		t.Fatalf("send: %+v", sent)
	}

	c := check(t, s, "finances")
	if c.Unread != 1 || len(c.Messages) != 1 || c.Messages[0].Subject != "Batch time?" || !c.Messages[0].ReplyNeeded {
		t.Fatalf("check: %+v", c)
	}
	raw, _ := json.Marshal(c)
	if strings.Contains(string(raw), "When should") || strings.Contains(string(raw), `"body"`) {
		t.Fatalf("check leaked a body: %s", raw)
	}

	r := mailCall(t, s, "mail_read", map[string]any{"me": "finances", "id": float64(sent.ID)}).(mailReadResult)
	if len(r.Messages) != 1 || r.Messages[0].Body != "When should I batch your asks?" || r.Messages[0].ReadAt == "" {
		t.Fatalf("read: %+v", r)
	}
	c = check(t, s, "finances")
	if c.Unread != 0 || c.Open != 1 || len(c.Messages) != 0 {
		t.Fatalf("after read: %+v", c)
	}
	c = mailCall(t, s, "mail_check", map[string]any{"me": "finances", "include_read": true}).(mailCheckResult)
	if len(c.Messages) != 1 || c.Messages[0].ReadAt == "" {
		t.Fatalf("include_read: %+v", c)
	}

	// Reply-needed mail can't be archived without an outcome.
	e := mailCallErr(t, s, "mail_archive", map[string]any{"me": "finances", "ids": []any{float64(sent.ID)}})
	if !strings.Contains(e.Error, "outcome") {
		t.Fatalf("archive without outcome: %+v", e)
	}
	a := mailCall(t, s, "mail_archive", map[string]any{"me": "finances", "ids": []any{float64(sent.ID)}, "outcome": "2 PM daily"}).(mailArchiveResult)
	if a.Archived != 1 {
		t.Fatalf("archive: %+v", a)
	}
	raw, _ = json.Marshal(check(t, s, "finances"))
	if string(raw) != `{"unread":0}` {
		t.Fatalf("after archive: %s", raw)
	}

	// Archived, never deleted: the thread still reads back.
	r = mailCall(t, s, "mail_read", map[string]any{"me": "finances", "thread": float64(sent.Thread)}).(mailReadResult)
	if len(r.Messages) != 1 || r.Messages[0].ArchivedAt == "" || r.Messages[0].Outcome != "2 PM daily" {
		t.Fatalf("archived read: %+v", r)
	}

	// The sender sees the outcome once.
	c = check(t, s, "scheduler")
	if len(c.Resolved) != 1 || c.Resolved[0].Outcome != "2 PM daily" || c.Resolved[0].By != "finances" {
		t.Fatalf("resolved: %+v", c)
	}
	if c = check(t, s, "scheduler"); len(c.Resolved) != 0 {
		t.Fatalf("resolved repeated: %+v", c)
	}
}

func TestMail_FYIArchivesWithoutOutcome(t *testing.T) {
	s := setupStore(t)
	m := send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "Picks list refreshed", "body": "x"})
	a := mailCall(t, s, "mail_archive", map[string]any{"me": "picks", "thread": float64(m.Thread)}).(mailArchiveResult)
	if a.Archived != 1 {
		t.Fatalf("archive: %+v", a)
	}
	// Idempotent by id; and no outcome means nothing in the sender's resolved list.
	a = mailCall(t, s, "mail_archive", map[string]any{"me": "picks", "ids": []any{float64(m.ID)}}).(mailArchiveResult)
	if a.Archived != 0 {
		t.Fatalf("re-archive: %+v", a)
	}
	if c := check(t, s, "claude"); len(c.Resolved) != 0 {
		t.Fatalf("resolved: %+v", c)
	}
}

func TestMail_OnlyRecipientArchives(t *testing.T) {
	s := setupStore(t)
	m := send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "Short test subject", "body": "b"})
	e := mailCallErr(t, s, "mail_archive", map[string]any{"me": "claude", "ids": []any{float64(m.ID)}})
	if !strings.Contains(e.Error, "only the recipient") {
		t.Fatalf("got %+v", e)
	}
	e = mailCallErr(t, s, "mail_archive", map[string]any{"me": "claude", "thread": float64(m.Thread)})
	if !strings.Contains(e.Error, "nothing to archive") {
		t.Fatalf("got %+v", e)
	}
}

func TestMail_Validation(t *testing.T) {
	s := setupStore(t)
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"from": "jz", "to": "claude", "subject": "Short test subject", "body": "b"}, "JZ's"},
		{map[string]any{"from": "claude", "to": "finance", "subject": "Short test subject", "body": "b"}, "unknown mailbox"},
		{map[string]any{"from": "nobody", "to": "claude", "subject": "Short test subject", "body": "b"}, "unknown mailbox"},
		{map[string]any{"from": "claude", "to": "picks", "body": "b"}, "subject"},
		{map[string]any{"from": "claude", "to": "picks", "subject": "Short test subject", "body": "  "}, "body"},
		{map[string]any{"from": "claude", "to": "picks", "subject": "two\nlines", "body": "b"}, "single line"},
		{map[string]any{"from": "claude", "reply_to": float64(999), "body": "b"}, "reply_to"},
		{map[string]any{"to": "picks", "subject": "Short test subject", "body": "b"}, "from"},
	}
	for _, c := range cases {
		e := mailCallErr(t, s, "mail_send", c.args)
		if !strings.Contains(e.Error, c.want) {
			t.Errorf("%v: error %q, want %q", c.args, e.Error, c.want)
		}
	}
	e := mailCallErr(t, s, "mail_send", map[string]any{"from": "claude", "to": "finance", "subject": "Short test subject", "body": "b"})
	if len(e.Suggestions) == 0 || e.Suggestions[0] != "finances" || len(e.Available) != len(defaultMailboxes) {
		t.Fatalf("unknown slug hints: %+v", e)
	}
	for _, tool := range []string{"mail_check", "mail_read", "mail_archive"} {
		e := mailCallErr(t, s, tool, map[string]any{"me": "jz", "thread": float64(1)})
		if !strings.Contains(e.Error, "mail_subjects") {
			t.Errorf("%s as jz: %q", tool, e.Error)
		}
	}
	mailCallErr(t, s, "mail_read", map[string]any{"me": "claude"})
	mailCallErr(t, s, "mail_archive", map[string]any{"me": "claude", "outcome": "a\nb", "thread": float64(1)})
}

func TestMail_RetiredMailbox(t *testing.T) {
	s := setupStore(t)
	m := send(t, s, map[string]any{"from": "claude", "to": "tripper", "subject": "Short test subject", "body": "b"})
	if _, err := s.db.Exec(`UPDATE mail_mailboxes SET active=0 WHERE slug='tripper'`); err != nil {
		t.Fatal(err)
	}
	mailCallErr(t, s, "mail_send", map[string]any{"from": "claude", "to": "tripper", "subject": "Short test subject", "body": "b"})
	if c := check(t, s, "tripper"); c.Unread != 1 {
		t.Fatalf("retired box can't check: %+v", c)
	}
	mailCall(t, s, "mail_archive", map[string]any{"me": "tripper", "ids": []any{float64(m.ID)}})
}

func TestMail_ReplyThreading(t *testing.T) {
	s := setupStore(t)
	q := send(t, s, map[string]any{"from": "car-life", "to": "finances", "subject": "Insurance renewal", "body": "?", "reply_needed": true})
	a := send(t, s, map[string]any{"from": "finances", "reply_to": float64(q.ID), "body": "Paid."})
	if a.Thread != q.Thread || a.To != "car-life" {
		t.Fatalf("reply: %+v", a)
	}
	b := send(t, s, map[string]any{"from": "car-life", "reply_to": float64(a.ID), "body": "thanks"})
	r := mailCall(t, s, "mail_read", map[string]any{"me": "car-life", "thread": float64(q.Thread)}).(mailReadResult)
	if len(r.Messages) != 3 {
		t.Fatalf("thread: %+v", r)
	}
	if r.Messages[1].Subject != "Re: Insurance renewal" || r.Messages[2].Subject != "Re: Insurance renewal" {
		t.Fatalf("subjects: %q %q", r.Messages[1].Subject, r.Messages[2].Subject)
	}
	if r.Messages[1].InReplyTo != q.ID || r.Messages[2].InReplyTo != a.ID || b.To != "finances" {
		t.Fatalf("links: %+v / %+v", r.Messages, b)
	}
	// Reading a thread marks only mail addressed to the reader.
	if r.Messages[0].ReadAt != "" || r.Messages[1].ReadAt == "" {
		t.Fatalf("read flags: %+v", r.Messages)
	}
	// Replying to your own message goes to its recipient.
	c := send(t, s, map[string]any{"from": "car-life", "reply_to": float64(q.ID), "body": "also"})
	if c.To != "finances" {
		t.Fatalf("self-reply to: %+v", c)
	}
}

func TestMail_JZStateIsIndependent(t *testing.T) {
	s := setupStore(t)
	seen := send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "Watched send test", "body": "b", "jz_seen": true})
	unseen := send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "not watched", "body": "b"})
	if n, _ := s.JZUnreadCount(); n != 1 {
		t.Fatalf("jz unread = %d, want 1 (jz_seen arrives read)", n)
	}
	// The recipient's archive doesn't touch JZ's flag.
	mailCall(t, s, "mail_archive", map[string]any{"me": "picks", "ids": []any{float64(seen.ID), float64(unseen.ID)}})
	if n, _ := s.JZUnreadCount(); n != 1 {
		t.Fatalf("archive changed jz state: %d", n)
	}
	// JZ reading doesn't mark it read for the bot.
	third := send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "Third test message", "body": "b"})
	if err := s.MarkJZ([]int64{third.Thread}, true); err != nil {
		t.Fatal(err)
	}
	if c := check(t, s, "picks"); c.Unread != 1 {
		t.Fatalf("jz read changed bot state: %+v", c)
	}
}

func TestMail_StaysOutOfMemory(t *testing.T) {
	s := setupStore(t)
	send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "zebraword sighting", "body": "zebraword"})
	if n, _ := s.GlobalPendingCount(); n != 0 {
		t.Fatalf("mail in review queue: %d", n)
	}
	if p, _ := s.PendingFiles(); len(p) != 0 {
		t.Fatalf("pending files: %+v", p)
	}
	if ns, _ := s.ListNamespaces(); len(ns) != 0 {
		t.Fatalf("mail minted a namespace: %v", ns)
	}
	hits, err := s.Search(SearchOptions{Query: "zebraword"})
	if err != nil || len(hits) != 0 {
		t.Fatalf("search found mail: %v %+v", err, hits)
	}
	rec := mailCall(t, s, "recent", map[string]any{}).(recentResult)
	if rec.Total != 0 {
		t.Fatalf("recent found mail: %+v", rec)
	}
}

func TestMail_InstructionsMentionMailCheck(t *testing.T) {
	got := serverInstructions()
	if !strings.Contains(got, "mail_check(me)") || !strings.Contains(got, `to="jz"`) || !strings.Contains(got, "mail_subjects") {
		t.Fatalf("instructions: %q", got)
	}
}

// ── /mail page ────────────────────────────────────────────────────────────────

func mailMux(t *testing.T, s *SQLiteStore) (*http.ServeMux, *http.Cookie) {
	t.Helper()
	srv := newServer(config{}, s)
	if err := s.CreateSession("tok"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv.registerUIRoutes(mux)
	srv.registerMailRoutes(mux)
	return mux, &http.Cookie{Name: sessionCookieName, Value: "tok"}
}

func get(mux *http.ServeMux, c *http.Cookie, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	if c != nil {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func post(mux *http.ServeMux, c *http.Cookie, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(c)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func TestMailUI_NeedsLogin(t *testing.T) {
	s := setupStore(t)
	mux, _ := mailMux(t, s)
	rr := get(mux, nil, "/mail")
	if rr.Code != http.StatusFound || rr.Header().Get("Location") != "/ui/login" {
		t.Fatalf("got %d %q", rr.Code, rr.Header().Get("Location"))
	}
}

func TestMailUI_SkimReadAndMark(t *testing.T) {
	s := setupStore(t)
	mux, c := mailMux(t, s)
	q := send(t, s, map[string]any{"from": "scheduler", "to": "finances", "subject": "Batch time?", "body": "**when?**", "reply_needed": true})
	send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "Seen already", "body": "b", "jz_seen": true})
	done := send(t, s, map[string]any{"from": "claude", "to": "career", "subject": "Resume v3 review", "body": "b", "reply_needed": true})
	mailCall(t, s, "mail_archive", map[string]any{"me": "career", "thread": float64(done.Thread), "outcome": "Sent v3"})

	body := get(mux, c, "/mail?view=all").Body.String()
	if !strings.Contains(body, "Batch time?") || strings.Contains(body, "Seen already") {
		t.Fatalf("default view should be JZ-unread only:\n%s", body)
	}
	if !strings.Contains(body, "awaiting finances") || !strings.Contains(body, "→ Sent v3") {
		t.Fatalf("missing awaiting/outcome:\n%s", body)
	}
	if all := get(mux, c, "/mail?view=all&show=all").Body.String(); !strings.Contains(all, "Seen already") {
		t.Fatal("show=all missing jz_seen mail")
	}
	if regular := get(mux, c, "/ui/").Body.String(); strings.Contains(regular, "/mail") {
		t.Fatal("regular UI links to /mail")
	}

	// Opening a thread marks it read for JZ, not for the bot.
	tv := get(mux, c, "/mail/t/"+mailID(q.Thread)+"?back=/mail")
	if tv.Code != 200 || !strings.Contains(tv.Body.String(), "<strong>when?</strong>") || !regexp.MustCompile(` C[SD]T`).MatchString(tv.Body.String()) {
		t.Fatalf("thread view %d:\n%s", tv.Code, tv.Body.String())
	}
	if n, _ := s.JZUnreadCount(); n != 1 {
		t.Fatalf("jz unread after open = %d", n)
	}
	if ch := check(t, s, "finances"); ch.Unread != 1 {
		t.Fatalf("opening on /mail marked the bot's copy: %+v", ch)
	}

	// Mark unread, then mark-all-read scoped to a filter.
	post(mux, c, "/mail/mark", url.Values{"action": {"unread"}, "thread": {mailID(q.Thread)}})
	if n, _ := s.JZUnreadCount(); n != 2 {
		t.Fatalf("after mark unread = %d", n)
	}
	rr := post(mux, c, "/mail/mark", url.Values{"scope": {"filter"}, "action": {"read"}, "view": {"all"}, "box": {"career"}, "back": {"/mail?view=all&box=career"}})
	if rr.Code != http.StatusFound || rr.Header().Get("Location") != "/mail?view=all&box=career" {
		t.Fatalf("mark redirect %d %q", rr.Code, rr.Header().Get("Location"))
	}
	if n, _ := s.JZUnreadCount(); n != 1 {
		t.Fatalf("filter-scoped mark-all touched other threads: %d", n)
	}
	if rr := post(mux, c, "/mail/mark", url.Values{"thread": {mailID(q.Thread)}, "back": {"https://evil.example"}}); rr.Header().Get("Location") != "/mail" {
		t.Fatalf("open redirect: %q", rr.Header().Get("Location"))
	}
	if get(mux, c, "/mail/t/999").Code != 404 {
		t.Fatal("missing thread should 404")
	}
}

func mailID(n int64) string { return strconv.FormatInt(n, 10) }

// ── jz mailbox, subjects ─────────────────────────────────────────────────────

func subjects(t *testing.T, s *SQLiteStore, args map[string]any) mailSubjectsResult {
	t.Helper()
	return mailCall(t, s, "mail_subjects", args).(mailSubjectsResult)
}

func TestMail_SubjectRules(t *testing.T) {
	s := setupStore(t)
	long70 := strings.Repeat("a", 66) + " bcd" // 70 chars, two words
	long61 := strings.Repeat("a", 57) + " bcd" // 61
	ok := []map[string]any{
		{"from": "claude", "to": "picks", "subject": long70, "body": "b"},
		{"from": "claude", "to": "jz", "subject": strings.Repeat("é", 55) + " ok", "body": "b"}, // 58 runes, >60 bytes
		{"from": "claude", "to": "picks", "subject": "Approve $40 Costco reorder by Fri?", "body": "b"},
	}
	for _, a := range ok {
		send(t, s, a)
	}
	bad := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"from": "claude", "to": "picks", "subject": long70 + "x", "body": "b"}, "max 70"},
		{map[string]any{"from": "claude", "to": "jz", "subject": long61, "body": "b"}, "max 60 for jz"},
		{map[string]any{"from": "claude", "to": "jz", "subject": "Update", "body": "b"}, "too vague"},
		{map[string]any{"from": "claude", "to": "picks", "subject": "Re: Quick question!", "body": "b"}, "too vague"},
		{map[string]any{"from": "claude", "to": "picks", "subject": "Insurance", "body": "b"}, "too vague"},
		{map[string]any{"from": "claude", "to": "picks", "subject": "  ", "body": "b"}, "subject"},
	}
	for _, c := range bad {
		if e := mailCallErr(t, s, "mail_send", c.args); !strings.Contains(e.Error, c.want) {
			t.Errorf("%v: %q, want %q", c.args["subject"], e.Error, c.want)
		}
	}
	// A defaulted reply subject is never rejected; it's fitted with an ellipsis.
	orig := send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": long70, "body": "b"})
	rep := send(t, s, map[string]any{"from": "picks", "reply_to": float64(orig.ID), "body": "ok"})
	m, _ := s.mailByID(rep.ID, false)
	if !strings.HasPrefix(m.Subject, "Re: aaa") || !strings.HasSuffix(m.Subject, "…") || len([]rune(m.Subject)) != 70 {
		t.Fatalf("fitted reply subject %q (%d)", m.Subject, len([]rune(m.Subject)))
	}
}

func TestMail_JZMailbox(t *testing.T) {
	s := setupStore(t)
	empty := subjects(t, s, map[string]any{"mailbox": "jz"})
	if raw, _ := json.Marshal(empty); string(raw) != `{"mailbox":"jz","unread":0,"total":0}` {
		t.Fatalf("empty subjects: %s", raw)
	}
	a := send(t, s, map[string]any{"from": "finances", "to": "jz", "subject": "Approve $40 Costco reorder by Fri?", "body": "details", "reply_needed": true})
	send(t, s, map[string]any{"from": "scheduler", "to": "jz", "subject": "Dentist moved to Tue 3 PM", "body": "fyi", "jz_seen": true})
	send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "Bot-only chatter here", "body": "b"})

	r := subjects(t, s, map[string]any{"mailbox": "JZ"})
	if r.Total != 2 || r.Unread != 1 || len(r.Lines) != 2 {
		t.Fatalf("subjects: %+v", r)
	}
	if !regexp.MustCompile(`^m\d+ · \d+m · scheduler · Dentist moved to Tue 3 PM$`).MatchString(r.Lines[0]) {
		t.Errorf("jz_seen line (should be read, newest first): %q", r.Lines[0])
	}
	if !strings.HasSuffix(r.Lines[1], "finances · Approve $40 Costco reorder by Fri? · unread · reply needed") {
		t.Errorf("unread line: %q", r.Lines[1])
	}
	// Listing is read-only.
	if again := subjects(t, s, map[string]any{"mailbox": "jz"}); again.Unread != 1 {
		t.Fatalf("subjects changed state: %+v", again)
	}
	if open, unread, _ := s.JZInboxCounts(); open != 2 || unread != 1 {
		t.Fatalf("inbox counts %d/%d", open, unread)
	}
	// Bots can't handle JZ's mail.
	e := mailCallErr(t, s, "mail_archive", map[string]any{"me": "finances", "ids": []any{float64(a.ID)}})
	if !strings.Contains(e.Error, "only the recipient") {
		t.Fatalf("bot archived jz mail: %+v", e)
	}
	if l := subjects(t, s, map[string]any{"mailbox": "picks", "limit": float64(1)}); len(l.Lines) != 1 || l.Total != 1 {
		t.Fatalf("picks: %+v", l)
	}
	mailCallErr(t, s, "mail_subjects", map[string]any{"mailbox": "nobody"})
}

func TestMailUI_JZMailbox(t *testing.T) {
	s := setupStore(t)
	mux, c := mailMux(t, s)
	ask := send(t, s, map[string]any{"from": "finances", "to": "jz", "subject": "Approve $40 Costco reorder by Fri?", "body": "details", "reply_needed": true})
	send(t, s, map[string]any{"from": "claude", "to": "picks", "subject": "Bot-only chatter here", "body": "b"})

	// Default view is JZ's mailbox as a subject list.
	body := get(mux, c, "/mail").Body.String()
	if !strings.Contains(body, "Approve $40 Costco reorder by Fri?") || strings.Contains(body, "Bot-only chatter") {
		t.Fatalf("default /mail should be the jz mailbox:\n%s", body)
	}
	if !strings.Contains(body, "To me · 1 open, 1 unread") || !strings.Contains(body, "All bot mail · 2 unread") {
		t.Fatalf("tabs:\n%s", body)
	}
	if !strings.Contains(body, "Handled (archive)") {
		t.Fatal("jz view lacks archive")
	}
	if all := get(mux, c, "/mail?view=all").Body.String(); strings.Contains(all, `value="archive"`) {
		t.Fatal("all-mail view offers archive")
	}

	// Opening marks it read for JZ, who is the recipient here.
	get(mux, c, "/mail/t/"+mailID(ask.Thread))
	if r := subjects(t, s, map[string]any{"mailbox": "jz"}); r.Unread != 0 {
		t.Fatalf("open didn't mark jz mail read: %+v", r)
	}
	post(mux, c, "/mail/mark", url.Values{"action": {"unread"}, "thread": {mailID(ask.Thread)}})
	if r := subjects(t, s, map[string]any{"mailbox": "jz"}); r.Unread != 1 {
		t.Fatalf("mark unread didn't reach jz mail: %+v", r)
	}

	// A bot replies in the thread to another bot; JZ's archive only touches mail to jz.
	side := send(t, s, map[string]any{"from": "finances", "to": "scheduler", "reply_to": float64(ask.ID), "body": "cc"})
	post(mux, c, "/mail/mark", url.Values{"action": {"archive"}, "thread": {mailID(ask.Thread)}, "outcome": {"Approved"}})
	if r := subjects(t, s, map[string]any{"mailbox": "jz"}); r.Total != 0 {
		t.Fatalf("archive left jz mail open: %+v", r)
	}
	if m, _ := s.mailByID(side.ID, false); m.ArchivedAt != "" {
		t.Fatal("JZ archived a bot's mail")
	}
	if m, _ := s.mailByID(ask.ID, true); m.ArchivedAt == "" || m.Outcome != "Approved" || m.Body != "details" {
		t.Fatalf("archived jz mail: %+v", m)
	}
	if r := check(t, s, "finances"); len(r.Resolved) != 1 || r.Resolved[0].Outcome != "Approved" || r.Resolved[0].By != "jz" {
		t.Fatalf("sender resolved: %+v", r)
	}
	if b := get(mux, c, "/mail").Body.String(); strings.Contains(b, "Approve $40") {
		t.Fatal("handled mail still in default jz view")
	}
	if b := get(mux, c, "/mail?view=jz&status=closed").Body.String(); !strings.Contains(b, "→ Approved") {
		t.Fatalf("handled view:\n%s", b)
	}
	if r := subjects(t, s, map[string]any{"mailbox": "jz", "include_archived": true}); len(r.Lines) != 1 || !strings.HasSuffix(r.Lines[0], "· handled") {
		t.Fatalf("include_archived: %+v", r)
	}
}
