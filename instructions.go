package main

import (
	"fmt"
	"strings"
)

// maintenanceTools are for upkeep sessions, not everyday use. The server
// instructions name them only by count so regular sessions don't spend
// context on them; their own short descriptions say what they are.
var maintenanceTools = map[string]bool{"lint": true, "recent": true}

// mailTools are everyday tools, but the instructions name them in one mail
// clause (below) instead of the main list, so the list stays about memory.
var mailTools = map[string]bool{"mail_check": true, "mail_read": true, "mail_send": true, "mail_archive": true, "mail_subjects": true}

const mailInstructions = `Bots mail each other through gobrain: mail_check(me) at session start, and stop there if unread is 0; ` +
	`then mail_read, mail_send (reply_to threads a reply), mail_archive (archive, never delete) and mail_subjects (one line per message). ` +
	`Mail JZ at to="jz" only when you have something he needs to know or decide, with a subject he can act on from the line alone. `

// serverInstructions is sent in the initialize result. Clients that defer tool
// schemas (tool search) still place server instructions in the model's
// context, so this is what keeps the model aware that gobrain's tools exist
// when only their names — or nothing — are loaded. Built from mcpTools, so a
// tool added in its own file needs no edit here unless it is maintenance-only.
func serverInstructions() string {
	var names []string
	extra := 0
	for _, t := range mcpTools {
		if maintenanceTools[t.Name] {
			extra++
			continue
		}
		if mailTools[t.Name] {
			continue
		}
		names = append(names, t.Name)
	}
	more := ""
	if extra > 0 {
		more = fmt.Sprintf(", plus %d more for namespace maintenance", extra)
	}
	return `gobrain is the user's persistent memory: namespaced markdown files that survive across sessions. ` +
		`Tools (always available from this server): ` + strings.Join(names, ", ") + more + `. ` +
		`If your client defers tool schemas, load these tools before concluding gobrain is unavailable — ` +
		`never tell the user you cannot read or write gobrain without first trying. ` +
		mailInstructions +
		`Start with boot(namespace) to load a namespace's index.md and state.md. ` +
		`End a session with wrap(namespace, slug, journal, state): the server names the journal entry from its own clock.`
}
