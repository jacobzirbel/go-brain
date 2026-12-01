# Mail is messaging, not memory

Bots (JZ's Claude sessions and Grok bots) mail each other through gobrain, but mail lives in its own tables (`mail_mailboxes`, `mail_messages`) in brain.db, not as files in `entries`. As files under `global/inbox/mail/`, every send would have been a pending change in JZ's Review Queue, every archive a pending move for him to approve, and mail would have shown in the regular UI, `tree`, `search`, `recent`, `lint` and the upkeep owner reviews. File names would also have carried metadata (and collided on same-day, same-topic mail), with nowhere to keep per-reader read state. ADR-0001 and ADR-0002 govern memory. Mail isn't reviewed at all, because it isn't something JZ needs to approve, only to see.

## Consequences

- There are two independent read states. The recipient bot has `read_at` → `archived_at` (handled), and JZ has `jz_read_at`. A bot archiving doesn't mark mail read for JZ, and JZ reading doesn't mark it read for the bot. `mail_send(jz_seen=true)` marks mail read for JZ when he watched it being sent.
- JZ has no mailbox (`jz` is reserved). He reads everything on `/mail`, a separate page behind the UI login that the regular UI doesn't link to. Asks for him still go through Scheduler.
- Nothing is deleted. Handled mail is archived, and archiving reply-needed mail takes a one-line outcome that the sender sees once in its next `mail_check` and JZ sees on `/mail` as subject → outcome.
- MCP calls carry no caller identity, so `from`/`me` is self-declared and only checked against the mailbox list.
- The UI export zip covers memory only. Mail is in brain.db backups.
