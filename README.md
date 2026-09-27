# fastmail-mcp

MCP server (stdio) that lets Claude manage a Fastmail mailbox through the JMAP API.

## Tools

| Tool | What it does |
|---|---|
| `list_mailboxes` | Folders with role, path, total/unread counts |
| `search_emails` | Search (sender, recipient, subject, full text, dates, unread, flagged, attachments, size, mailbox) |
| `get_email` / `get_thread` | Read an email or a whole conversation (HTML converted to text) |
| `top_senders` | Who fills the mailbox: count, unread, size, List-Unsubscribe |
| `update_emails` | Read/unread, flag, move (e.g. archive), add/remove label — by ids or by filter, with `dry_run` |
| `delete_emails` | Move to Trash (default) or delete permanently — by ids or filter, with `dry_run` |
| `send_email` | Send or save a draft; in-thread replies and reply-all |
| `list_identities` | Available From addresses |
| `create_mailbox` | New folder |

Mailboxes can be referred to by name, full path (`Work/Clients`), role (`inbox`, `archive`, `trash`, `spam`, `sent`, `drafts`) or id.
Bulk operations by filter require a non-empty filter and act on at most `max` (default 500) newest matches.

## Setup

1. In Fastmail: **Settings → Privacy & Security → Integrations → API tokens → New API token**.
   Scopes: *Email* (read-write), plus *Email submission* if you want to send mail.
2. Build: `go build -o fastmail-mcp .`
3. Register with Claude Code:

   ```sh
   claude mcp add fastmail --scope user -e FASTMAIL_API_TOKEN=fmu1-... -- /absolute/path/to/fastmail-mcp
   ```

`FASTMAIL_SESSION_URL` can override the JMAP session URL (default `https://api.fastmail.com/jmap/session`).

## Development

`go test ./...` runs the tools against an in-memory fake JMAP server.
