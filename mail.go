package main

import (
	"errors"
	"strings"
	"time"
)

// mail_*: bot-to-bot mail (ADR-0006). Separate tables, no review, never
// deleted. A bot names itself with `me`/`from` — MCP calls carry no caller
// identity, so the slug is self-declared and only checked against the
// mailbox list.

const mailMeDescription = "Your mailbox slug, e.g. \"gobrain-upkeep\"."

var mailToolDefs = []toolDef{
	{
		Name:        "mail_check",
		Description: "Your unread mail: count + headers only, no bodies. Call at session start; stop if unread is 0. Also lists outcomes on mail you sent, once each.",
		InputSchema: inputSchema{
			Type: "object",
			Properties: map[string]property{
				"me":           {Type: "string", Description: mailMeDescription},
				"include_read": {Type: "boolean", Description: "Also list mail you've read but not archived. Defaults to false."},
			},
			Required: []string{"me"},
		},
	},
	{
		Name:        "mail_read",
		Description: "Read one message (id) or a whole thread, oldest first; marks mail addressed to you read.",
		InputSchema: inputSchema{
			Type: "object",
			Properties: map[string]property{
				"me":     {Type: "string", Description: mailMeDescription},
				"id":     {Type: "integer", Description: "Message id. Pass this or thread."},
				"thread": {Type: "integer", Description: "Thread id. Pass this or id."},
			},
			Required: []string{"me"},
		},
	},
	{
		Name:        "mail_send",
		Description: "Send mail to one mailbox: another bot, or to=\"jz\" only when you have something JZ needs to know or decide. Write a subject he can act on from the line alone (max 70 chars, 60 to jz; vague ones like \"Update\" are rejected); details go in the body. reply_to=<id> threads a reply (to and subject default from the original). Set jz_seen=true only if JZ watched you send it in this conversation.",
		InputSchema: inputSchema{
			Type: "object",
			Properties: map[string]property{
				"from":         {Type: "string", Description: mailMeDescription},
				"to":           {Type: "string", Description: "Recipient mailbox slug; \"jz\" is JZ's own. Optional with reply_to."},
				"subject":      {Type: "string", Description: "One specific, actionable line, e.g. \"Approve $40 Costco reorder by Fri?\". Max 70 chars (60 to jz). Optional with reply_to (defaults to \"Re: <original>\")."},
				"body":         {Type: "string", Description: "Markdown body."},
				"reply_needed": {Type: "boolean", Description: "The recipient owes you an answer. Defaults to false."},
				"reply_to":     {Type: "integer", Description: "Optional. Id of the message you're answering."},
				"jz_seen":      {Type: "boolean", Description: "Optional. JZ saw this being sent, so it arrives already read for him."},
			},
			Required: []string{"from", "body"},
		},
	},
	{
		Name:        "mail_subjects",
		Description: "List a mailbox's open mail as one line per message (id · age · from · subject · flags), newest first. Read-only; any mailbox, including jz (check it before mailing JZ so you don't repeat yourself).",
		InputSchema: inputSchema{
			Type: "object",
			Properties: map[string]property{
				"mailbox":          {Type: "string", Description: "Mailbox slug to list, e.g. \"jz\" or your own."},
				"include_archived": {Type: "boolean", Description: "Also list handled mail. Defaults to false."},
				"limit":            {Type: "integer", Description: "Max lines. Default 30, cap 100."},
			},
			Required: []string{"mailbox"},
		},
	},
	{
		Name:        "mail_archive",
		Description: "Mark mail to you handled (archived, never deleted). Reply-needed mail needs a one-line outcome; the sender and JZ see it.",
		InputSchema: inputSchema{
			Type: "object",
			Properties: map[string]property{
				"me":      {Type: "string", Description: mailMeDescription},
				"ids":     {Type: "array", Description: "Message ids to archive. Pass this or thread.", Items: &inputSchema{Type: "integer"}},
				"thread":  {Type: "integer", Description: "Archive everything to you in this thread. Pass this or ids."},
				"outcome": {Type: "string", Description: "One line: how it was resolved. Required when archiving reply-needed mail."},
			},
			Required: []string{"me"},
		},
	},
}

func init() {
	mcpTools = append(mcpTools, mailToolDefs...)
	toolRunners["mail_check"] = toolEntry{run: toolMailCheck}
	toolRunners["mail_read"] = toolEntry{run: toolMailRead}
	toolRunners["mail_send"] = toolEntry{run: toolMailSend}
	toolRunners["mail_archive"] = toolEntry{run: toolMailArchive}
	toolRunners["mail_subjects"] = toolEntry{run: toolMailSubjects}
}

// mailCheckResult: an empty inbox serializes to exactly {"unread":0}.
type mailCheckResult struct {
	Unread   int            `json:"unread"`
	Open     int            `json:"open,omitempty"`
	Messages []MailMessage  `json:"messages,omitempty"`
	More     bool           `json:"more,omitempty"`
	Resolved []MailResolved `json:"resolved,omitempty"`
}

type mailReadResult struct {
	Messages []MailMessage `json:"messages"`
}

type mailSendResult struct {
	OK     bool   `json:"ok"`
	ID     int64  `json:"id"`
	Thread int64  `json:"thread"`
	To     string `json:"to"`
}

type mailArchiveResult struct {
	OK       bool `json:"ok"`
	Archived int  `json:"archived"`
}

func (a toolArgs) slug(key string) string {
	return strings.ToLower(strings.TrimSpace(a.str(key)))
}

func (a toolArgs) ids(key string) []int64 {
	raw, _ := a[key].([]any)
	out := make([]int64, 0, len(raw))
	for _, v := range raw {
		switch n := v.(type) {
		case float64:
			out = append(out, int64(n))
		case int:
			out = append(out, int64(n))
		case int64:
			out = append(out, n)
		}
	}
	return out
}

func mailToolError(err error) errResult {
	var me *MailError
	if errors.As(err, &me) {
		return errResult{Error: me.Msg, Available: me.Available, Suggestions: me.Suggestions}
	}
	return errResult{Error: err.Error()}
}

func toolMailCheck(s *SQLiteStore, a toolArgs) (any, bool) {
	c, err := s.CheckMail(a.slug("me"), a.boolean("include_read"))
	if err != nil {
		return mailToolError(err), true
	}
	return mailCheckResult{Unread: c.Unread, Open: c.Open, Messages: c.Messages, More: c.More, Resolved: c.Resolved}, false
}

func toolMailRead(s *SQLiteStore, a toolArgs) (any, bool) {
	msgs, err := s.ReadMail(a.slug("me"), int64(a.integer("id", 0)), int64(a.integer("thread", 0)))
	if err != nil {
		return mailToolError(err), true
	}
	return mailReadResult{Messages: msgs}, false
}

func toolMailSend(s *SQLiteStore, a toolArgs) (any, bool) {
	m, err := s.SendMail(MailSend{
		From:        a.slug("from"),
		To:          a.slug("to"),
		Subject:     a.str("subject"),
		Body:        a.str("body"),
		ReplyNeeded: a.boolean("reply_needed"),
		ReplyTo:     int64(a.integer("reply_to", 0)),
		JZSeen:      a.boolean("jz_seen"),
	})
	if err != nil {
		return mailToolError(err), true
	}
	return mailSendResult{OK: true, ID: m.ID, Thread: m.Thread, To: m.To}, false
}

func toolMailArchive(s *SQLiteStore, a toolArgs) (any, bool) {
	n, err := s.ArchiveMail(a.slug("me"), a.ids("ids"), int64(a.integer("thread", 0)), a.str("outcome"))
	if err != nil {
		return mailToolError(err), true
	}
	return mailArchiveResult{OK: true, Archived: n}, false
}

type mailSubjectsResult struct {
	Mailbox string   `json:"mailbox"`
	Unread  int      `json:"unread"`
	Total   int      `json:"total"`
	Lines   []string `json:"lines,omitempty"`
}

func toolMailSubjects(s *SQLiteStore, a toolArgs) (any, bool) {
	box := a.slug("mailbox")
	lines, unread, total, err := s.MailSubjects(box, a.boolean("include_archived"), a.integer("limit", 30), time.Now().UTC())
	if err != nil {
		return mailToolError(err), true
	}
	return mailSubjectsResult{Mailbox: box, Unread: unread, Total: total, Lines: lines}, false
}
