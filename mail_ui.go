package main

import (
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // /mail renders Chicago time even if the VM lacks zoneinfo
)

// /mail: JZ's mail page (ADR-0006). Its own page behind the same login as /ui,
// deliberately not linked from the regular UI. Default view: JZ's own jz
// mailbox as a subject list; "All bot mail" shows every bot's mail with his
// read flags. He can mark threads read/unread (or everything in the current
// filter read) and archive mail to jz as handled. Other bots' read/archive
// state is never touched from here, and nothing is ever deleted.

// mailDisplayZone is where /mail shows times. Stored times stay UTC.
var mailDisplayZone = func() *time.Location {
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		return time.UTC
	}
	return loc
}()

func mailClock(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return rfc
	}
	return t.In(mailDisplayZone).Format("Jan 2 3:04 PM MST")
}

func mailAge(rfc string) string { return mailAgeAt(rfc, time.Now()) }

var mailFuncs = template.FuncMap{
	"clock": mailClock,
	"age":   mailAge,
	"md": func(src string) template.HTML {
		h, err := renderMarkdown(src)
		if err != nil {
			return template.HTML(template.HTMLEscapeString(src))
		}
		return h
	},
}

var mailTemplates = template.Must(template.New("mail").Funcs(mailFuncs).Parse(mailTemplateSrc))

func (s *server) registerMailRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /mail", s.uiAuth(s.handleMailList))
	mux.HandleFunc("GET /mail/t/{thread}", s.uiAuth(s.handleMailThread))
	mux.HandleFunc("POST /mail/mark", s.uiAuth(s.handleMailMark))
}

// mailDefaultView is what a bare /mail shows: "jz" (JZ's own mailbox as a
// subject list) or "all" (every bot's mail, unread-for-JZ first).
var mailDefaultView = "jz"

func mailView(v url.Values) string {
	switch v.Get("view") {
	case "jz", "all":
		return v.Get("view")
	}
	return mailDefaultView
}

// mailFilterFrom reads a view's filter. The jz view defaults to open mail
// (not yet handled), read or not; the all view to mail JZ hasn't read.
func mailFilterFrom(v url.Values) MailFilter {
	f := MailFilter{
		Box:    strings.ToLower(strings.TrimSpace(v.Get("box"))),
		Status: v.Get("status"),
		Reply:  v.Get("reply") == "1",
	}
	if mailView(v) == "jz" {
		f.ToJZ = true
		f.Unread = v.Get("show") == "unread"
		if f.Status == "" {
			f.Status = "open"
		}
	} else {
		f.Unread = v.Get("show") != "all"
	}
	if f.Status != "open" && f.Status != "closed" {
		f.Status = "" // "any"
	}
	return f
}

func mailFilterQuery(f MailFilter) string {
	q := url.Values{}
	if f.ToJZ != (mailDefaultView == "jz") {
		if f.ToJZ {
			q.Set("view", "jz")
		} else {
			q.Set("view", "all")
		}
	}
	if f.ToJZ {
		if f.Unread {
			q.Set("show", "unread")
		}
		if f.Status != "open" {
			q.Set("status", map[string]string{"": "any", "closed": "closed"}[f.Status])
		}
	} else {
		if !f.Unread {
			q.Set("show", "all")
		}
		if f.Status != "" {
			q.Set("status", f.Status)
		}
	}
	if f.Box != "" {
		q.Set("box", f.Box)
	}
	if f.Reply {
		q.Set("reply", "1")
	}
	return q.Encode()
}

// mailBack is the /mail URL that reproduces filter f.
func mailBack(f MailFilter) string {
	if q := mailFilterQuery(f); q != "" {
		return "/mail?" + q
	}
	return "/mail"
}

// safeMailBack keeps redirects and back links on the /mail list.
func safeMailBack(v string) string {
	if v == "/mail" || strings.HasPrefix(v, "/mail?") {
		return v
	}
	return "/mail"
}

func renderMail(w http.ResponseWriter, name string, data map[string]any, s *server) {
	jzOpen, jzUnread, _ := s.store.JZInboxCounts()
	allUnread, _ := s.store.JZUnreadCount()
	data["JZOpen"], data["JZUnread"], data["AllUnread"] = jzOpen, jzUnread, allUnread
	data["CSS"], data["ThemeJS"] = template.CSS(uiCSS), template.JS(themeBootJS)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := mailTemplates.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *server) handleMailList(w http.ResponseWriter, r *http.Request) {
	f := mailFilterFrom(r.URL.Query())
	threads, total, err := s.store.MailThreads(f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	boxes, err := s.store.Mailboxes(true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	renderMail(w, "mail_list", map[string]any{
		"Threads": threads, "Total": total, "Filter": f, "Back": mailBack(f), "Boxes": boxes,
	}, s)
}

func (s *server) handleMailThread(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("thread"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	msgs, err := s.store.MailThreadMessages(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(msgs) == 0 {
		http.NotFound(w, r)
		return
	}
	// Opening a thread is JZ reading it.
	if err := s.store.MarkJZ([]int64{id}, true); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jzOpen := false
	for _, m := range msgs {
		if m.To == jzMailbox && m.ArchivedAt == "" {
			jzOpen = true
		}
	}
	renderMail(w, "mail_thread", map[string]any{
		"Thread": id, "Messages": msgs, "Subject": msgs[0].Subject,
		"Back": safeMailBack(r.URL.Query().Get("back")), "ToJZOpen": jzOpen,
	}, s)
}

// handleMailMark is JZ acting on threads. action=read|unread sets his read
// flag; action=archive marks mail to the jz mailbox handled (archived, never
// deleted; other bots' mail is theirs to archive). scope=filter acts on every
// thread the posted filter shows (mark-all-read applies to the current filter,
// not all mail); otherwise on the posted thread ids.
func (s *server) handleMailMark(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	var ids []int64
	if r.FormValue("scope") == "filter" {
		threads, _, err := s.store.MailThreads(mailFilterFrom(r.Form))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, t := range threads {
			ids = append(ids, t.ID)
		}
	} else {
		for _, v := range r.Form["thread"] {
			if id, err := strconv.ParseInt(v, 10, 64); err == nil {
				ids = append(ids, id)
			}
		}
	}
	var err error
	switch r.FormValue("action") {
	case "archive":
		_, err = s.store.ArchiveJZ(ids, r.FormValue("outcome"))
	case "unread":
		err = s.store.MarkJZ(ids, false)
	default:
		err = s.store.MarkJZ(ids, true)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, safeMailBack(r.FormValue("back")), http.StatusFound)
}

const mailTemplateSrc = `
{{define "mail_head"}}<!DOCTYPE html><html><head><title>{{if .JZUnread}}({{.JZUnread}}) {{end}}gobrain mail</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<style>{{.CSS}}
.mail-list{width:100%;border-collapse:collapse}
.mail-list td{padding:.35em .5em;border-bottom:1px solid rgba(128,128,128,.2);vertical-align:top}
.mail-list tr.unread .subj{font-weight:700}
.mail-list tr.read{opacity:.6}
.mail-meta{font-size:.85em;opacity:.8;white-space:nowrap}
.mail-outcome{font-style:italic}
.mail-await{color:#c77700}
.mail-tabs{display:flex;gap:1.2em;margin:.6em 0}
.mail-tabs a.on{font-weight:700;text-decoration:underline}
.mail-filters{display:flex;gap:.6em;flex-wrap:wrap;align-items:center;margin:.6em 0}
.mail-msg{border:1px solid rgba(128,128,128,.3);border-radius:6px;padding:.6em .9em;margin:.8em 0}
.mail-msg h3{margin:.1em 0 .3em;font-size:1em}
</style>
<script>{{.ThemeJS}}</script>
</head><body>
<header><h1><a href="/mail">gobrain mail</a></h1><nav>
<button id="theme-toggle" type="button" class="theme-toggle" aria-label="Toggle theme" onclick="window.gbToggleTheme()">☾</button>
<a href="/ui/logout">Logout</a></nav>
<script>(function(){var b=document.getElementById('theme-toggle');if(b)b.textContent=window.gbCurrentTheme()==='dark'?'☀':'☾';})();</script>
</header>{{end}}

{{define "mail_list"}}{{template "mail_head" .}}
<main>
<nav class="mail-tabs">
  <a href="/mail?view=jz"{{if .Filter.ToJZ}} class="on"{{end}}>To me · {{.JZOpen}} open{{if .JZUnread}}, {{.JZUnread}} unread{{end}}</a>
  <a href="/mail?view=all"{{if not .Filter.ToJZ}} class="on"{{end}}>All bot mail · {{.AllUnread}} unread</a>
</nav>
<form class="mail-filters" method="GET" action="/mail">
  {{if .Filter.ToJZ}}
  <input type="hidden" name="view" value="jz">
  <select name="status"><option value="open">Open</option><option value="closed"{{if eq .Filter.Status "closed"}} selected{{end}}>Handled</option><option value="any"{{if eq .Filter.Status ""}} selected{{end}}>Open + handled</option></select>
  <label><input type="checkbox" name="show" value="unread"{{if .Filter.Unread}} checked{{end}}> unread only</label>
  {{else}}
  <input type="hidden" name="view" value="all">
  <select name="show"><option value="">Unread for me</option><option value="all"{{if not .Filter.Unread}} selected{{end}}>All mail</option></select>
  <select name="status"><option value="">Open + closed</option><option value="open"{{if eq .Filter.Status "open"}} selected{{end}}>Open</option><option value="closed"{{if eq .Filter.Status "closed"}} selected{{end}}>Closed</option></select>
  {{end}}
  <select name="box"><option value="">Any mailbox</option>{{range .Boxes}}<option value="{{.}}"{{if eq . $.Filter.Box}} selected{{end}}>{{.}}</option>{{end}}</select>
  <label><input type="checkbox" name="reply" value="1"{{if .Filter.Reply}} checked{{end}}> awaiting reply</label>
  <button type="submit">Filter</button>
</form>
<form method="POST" action="/mail/mark">
  <input type="hidden" name="back" value="{{.Back}}">
  <input type="hidden" name="view" value="{{if .Filter.ToJZ}}jz{{else}}all{{end}}">
  {{if .Filter.ToJZ}}{{if .Filter.Unread}}<input type="hidden" name="show" value="unread">{{end}}<input type="hidden" name="status" value="{{if .Filter.Status}}{{.Filter.Status}}{{else}}any{{end}}">
  {{else}}{{if not .Filter.Unread}}<input type="hidden" name="show" value="all">{{end}}{{if .Filter.Status}}<input type="hidden" name="status" value="{{.Filter.Status}}">{{end}}{{end}}
  {{if .Filter.Box}}<input type="hidden" name="box" value="{{.Filter.Box}}">{{end}}
  {{if .Filter.Reply}}<input type="hidden" name="reply" value="1">{{end}}
  <p>
    <button type="submit" name="action" value="read">Mark selected read</button>
    <button type="submit" name="action" value="unread">Mark selected unread</button>
    {{if .Filter.ToJZ}}<button type="submit" name="action" value="archive">Handled (archive)</button>{{end}}
    {{if .Threads}}<button type="submit" name="scope" value="filter">Mark all shown read ({{.Total}})</button>{{end}}
    <input type="hidden" name="action" value="read">
  </p>
  {{if .Threads}}
  <table class="mail-list">
  {{range .Threads}}
    <tr class="{{if .JZUnread}}unread{{else}}read{{end}}">
      <td><input type="checkbox" name="thread" value="{{.ID}}"></td>
      {{if $.Filter.ToJZ}}
      <td><a class="subj" href="/mail/t/{{.ID}}?back={{$.Back}}">{{.Subject}}</a>
        {{if not .ToJZOpen}}{{if .Outcome}} <span class="mail-outcome">→ {{.Outcome}}</span>{{else}} <span class="mail-meta">· handled</span>{{end}}{{end}}
      </td>
      <td class="mail-meta">{{.ToJZFrom}}{{if gt .Count 1}} · {{.Count}}{{end}}</td>
      <td class="mail-meta">{{age .LastAt}}</td>
      {{else}}
      <td><a class="subj" href="/mail/t/{{.ID}}?back={{$.Back}}">{{.Subject}}</a>
        {{if .Closed}}{{if .Outcome}} <span class="mail-outcome">→ {{.Outcome}}</span>{{else}} <span class="mail-meta">· handled</span>{{end}}
        {{else if .ReplyOpen}} <span class="mail-await">· awaiting {{.AwaitingBy}} · {{age .AwaitingAt}}</span>{{end}}
      </td>
      <td class="mail-meta">{{.From}} → {{.To}}{{if gt .Count 1}} · {{.Count}}{{end}}</td>
      <td class="mail-meta">{{clock .LastAt}}</td>
      {{end}}
    </tr>
  {{end}}
  </table>
  {{if gt .Total (len .Threads)}}<p class="mail-meta">Showing {{len .Threads}} of {{.Total}}.</p>{{end}}
  {{else}}<p>Nothing here{{if or .Filter.Unread .Filter.ToJZ}}: you're caught up{{end}}.</p>{{end}}
</form>
</main></body></html>{{end}}

{{define "mail_thread"}}{{template "mail_head" .}}
<main>
<p><a href="{{if .Back}}{{.Back}}{{else}}/mail{{end}}">← back</a></p>
<h2>{{.Subject}}</h2>
{{range .Messages}}
<div class="mail-msg">
  <h3>{{.Subject}}</h3>
  <div class="mail-meta">m{{.ID}} · {{.From}} → {{.To}} · {{clock .SentAt}}{{if .ReplyNeeded}} · reply needed{{end}}
    · {{if .ArchivedAt}}handled {{clock .ArchivedAt}}{{else if .ReadAt}}read by {{.To}}{{else}}unread by {{.To}}{{end}}</div>
  {{if .Outcome}}<p class="mail-outcome">Outcome: {{.Outcome}}</p>{{end}}
  <div>{{md .Body}}</div>
</div>
{{end}}
<form method="POST" action="/mail/mark">
  <input type="hidden" name="thread" value="{{.Thread}}">
  <input type="hidden" name="back" value="{{if .Back}}{{.Back}}{{else}}/mail{{end}}">
  {{if .ToJZOpen}}<input type="text" name="outcome" maxlength="200" placeholder="Optional one-line outcome for the sender">
  <button type="submit" name="action" value="archive">Handled (archive)</button>{{end}}
  <button type="submit" name="action" value="unread">Mark unread</button>
</form>
</main></body></html>{{end}}
`
