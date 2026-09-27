package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type tools struct{ c *Client }

func ptr[T any](v T) *T { return &v }

func textResult(s string) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}, nil, nil
}

func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return textResult(string(b))
}

func register(s *mcp.Server, c *Client) {
	t := &tools{c: c}
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)}

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_mailboxes",
		Description: "List all mailboxes (folders) with their role, full path and total/unread counts.",
		Annotations: readOnly,
	}, t.listMailboxes)

	mcp.AddTool(s, &mcp.Tool{
		Name: "search_emails",
		Description: "Search emails, newest first. Returns compact summaries (id, thread_id, from, subject, preview, mailboxes, flags) " +
			"and the total number of matches. Without a mailbox, Trash and Spam are excluded.",
		Annotations: readOnly,
	}, t.searchEmails)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_email",
		Description: "Read a single email: headers, readable body text (HTML converted to text), attachments and List-Unsubscribe links. Does not mark it as read.",
		Annotations: readOnly,
	}, t.getEmail)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_thread",
		Description: "Read a whole conversation thread (all emails, oldest first) by thread_id.",
		Annotations: readOnly,
	}, t.getThread)

	mcp.AddTool(s, &mcp.Tool{
		Name: "top_senders",
		Description: "Aggregate matching emails by sender: count, unread count, total size and whether they offer List-Unsubscribe. " +
			"Useful for finding newsletters and noise to clean up.",
		Annotations: readOnly,
	}, t.topSenders)

	mcp.AddTool(s, &mcp.Tool{
		Name: "update_emails",
		Description: "Change emails selected by explicit ids or by a search filter: mark read/unread, flag/unflag, move to a mailbox " +
			"(e.g. archive), or add/remove a mailbox (label). Use dry_run to preview what a filter matches before acting.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), IdempotentHint: true, OpenWorldHint: ptr(false)},
	}, t.updateEmails)

	mcp.AddTool(s, &mcp.Tool{
		Name: "delete_emails",
		Description: "Delete emails selected by ids or filter. By default moves them to Trash; permanent=true destroys them irrevocably. " +
			"Use dry_run to preview.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(false)},
	}, t.deleteEmails)

	mcp.AddTool(s, &mcp.Tool{
		Name: "send_email",
		Description: "Compose a plain-text email and send it, or save it as a draft (draft_only=true). " +
			"Set reply_to_email_id to reply in-thread (recipients and subject default from the original).",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(true)},
	}, t.sendEmail)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_identities",
		Description: "List sending identities (From addresses) available for send_email.",
		Annotations: readOnly,
	}, t.listIdentities)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_mailbox",
		Description: "Create a new mailbox (folder), optionally nested under a parent.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, t.createMailbox)
}

// ---- list_mailboxes ----

type listMailboxesArgs struct{}

func (t *tools) listMailboxes(ctx context.Context, _ *mcp.CallToolRequest, _ listMailboxesArgs) (*mcp.CallToolResult, any, error) {
	mbs, err := t.c.Mailboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	type row struct {
		ID     string `json:"id"`
		Path   string `json:"path"`
		Role   string `json:"role,omitempty"`
		Total  int    `json:"total"`
		Unread int    `json:"unread"`
	}
	rows := make([]row, len(mbs.List))
	for i, mb := range mbs.List {
		rows[i] = row{mb.ID, mbs.Path(mb.ID), mb.Role, mb.TotalEmails, mb.UnreadEmails}
	}
	return jsonResult(rows)
}

// ---- search_emails ----

type searchArgs struct {
	SearchFilter
	Limit  int `json:"limit,omitempty" jsonschema:"Max results to return (default 25, max 200)"`
	Offset int `json:"offset,omitempty" jsonschema:"Skip this many results (for paging)"`
}

func (t *tools) searchEmails(ctx context.Context, _ *mcp.CallToolRequest, a searchArgs) (*mcp.CallToolResult, any, error) {
	mbs, err := t.c.Mailboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	filter, err := a.SearchFilter.ToJMAP(mbs)
	if err != nil {
		return nil, nil, err
	}
	limit := clamp(a.Limit, 1, 200, 25)
	ids, total, err := t.c.QueryIDs(ctx, filter, max(a.Offset, 0), limit)
	if err != nil {
		return nil, nil, err
	}
	emails, err := t.c.GetEmails(ctx, ids, summaryProps, nil)
	if err != nil {
		return nil, nil, err
	}
	out := struct {
		Total    int            `json:"total"`
		Offset   int            `json:"offset"`
		Returned int            `json:"returned"`
		Emails   []EmailSummary `json:"emails"`
	}{Total: total, Offset: a.Offset, Returned: len(emails), Emails: make([]EmailSummary, len(emails))}
	for i, e := range emails {
		out.Emails[i] = summarize(e, mbs)
	}
	return jsonResult(out)
}

// ---- get_email / get_thread ----

type getEmailArgs struct {
	ID       string `json:"id" jsonschema:"Email id"`
	MaxChars int    `json:"max_chars,omitempty" jsonschema:"Truncate body to this many characters (default 20000)"`
}

func (t *tools) fetchFull(ctx context.Context, ids []string, maxChars int) ([]Email, error) {
	return t.c.GetEmails(ctx, ids, fullProps, map[string]any{
		"fetchTextBodyValues": true,
		"maxBodyValueBytes":   maxChars * 4,
	})
}

func formatEmail(e Email, mbs *Mailboxes, maxChars int) string {
	var b strings.Builder
	line := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	line("ID", e.ID)
	line("Thread", e.ThreadID)
	line("Date", e.ReceivedAt)
	line("From", joinAddrs(e.From))
	line("Reply-To", joinAddrs(e.ReplyTo))
	line("To", joinAddrs(e.To))
	line("Cc", joinAddrs(e.Cc))
	line("Bcc", joinAddrs(e.Bcc))
	line("Subject", e.Subject)
	line("Mailboxes", strings.Join(mbs.Names(e.MailboxIDs), ", "))
	var flags []string
	if !e.Keywords["$seen"] {
		flags = append(flags, "unread")
	}
	for _, k := range []string{"$flagged", "$answered", "$draft"} {
		if e.Keywords[k] {
			flags = append(flags, strings.TrimPrefix(k, "$"))
		}
	}
	line("Flags", strings.Join(flags, ", "))
	for _, att := range e.Attachments {
		name := att.Name
		if name == "" {
			name = "(unnamed)"
		}
		line("Attachment", fmt.Sprintf("%s (%s, %d KB)", name, att.Type, (att.Size+1023)/1024))
	}
	line("List-Unsubscribe", strings.Join(e.ListUnsubscribe, " "))
	b.WriteString("\n")
	b.WriteString(truncate(emailBody(e), maxChars))
	return b.String()
}

func (t *tools) getEmail(ctx context.Context, _ *mcp.CallToolRequest, a getEmailArgs) (*mcp.CallToolResult, any, error) {
	maxChars := clamp(a.MaxChars, 100, 200000, 20000)
	mbs, err := t.c.Mailboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	emails, err := t.fetchFull(ctx, []string{a.ID}, maxChars)
	if err != nil {
		return nil, nil, err
	}
	if len(emails) == 0 {
		return nil, nil, fmt.Errorf("email %q not found", a.ID)
	}
	return textResult(formatEmail(emails[0], mbs, maxChars))
}

type getThreadArgs struct {
	ThreadID         string `json:"thread_id" jsonschema:"Thread id (from search results)"`
	MaxCharsPerEmail int    `json:"max_chars_per_email,omitempty" jsonschema:"Truncate each body to this many characters (default 5000)"`
}

func (t *tools) getThread(ctx context.Context, _ *mcp.CallToolRequest, a getThreadArgs) (*mcp.CallToolResult, any, error) {
	maxChars := clamp(a.MaxCharsPerEmail, 100, 100000, 5000)
	var res struct {
		List []struct {
			EmailIDs []string `json:"emailIds"`
		} `json:"list"`
	}
	if err := t.c.Call1(ctx, "Thread/get", map[string]any{"ids": []string{a.ThreadID}}, &res); err != nil {
		return nil, nil, err
	}
	if len(res.List) == 0 {
		return nil, nil, fmt.Errorf("thread %q not found", a.ThreadID)
	}
	mbs, err := t.c.Mailboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	emails, err := t.fetchFull(ctx, res.List[0].EmailIDs, maxChars)
	if err != nil {
		return nil, nil, err
	}
	parts := make([]string, len(emails))
	for i, e := range emails {
		parts[i] = formatEmail(e, mbs, maxChars)
	}
	return textResult(fmt.Sprintf("Thread with %d emails\n\n", len(emails)) + strings.Join(parts, "\n\n========\n\n"))
}

// ---- selection helper for bulk operations ----

type selection struct {
	IDs    []string      `json:"ids,omitempty" jsonschema:"Explicit email ids to act on"`
	Filter *SearchFilter `json:"filter,omitempty" jsonschema:"Act on all emails matching this search (alternative to ids)"`
	Max    int           `json:"max,omitempty" jsonschema:"With a filter: act on at most this many newest matches (default 500, max 10000)"`
	DryRun bool          `json:"dry_run,omitempty" jsonschema:"Only report what would be affected, change nothing"`
}

// resolve returns the target IDs and the total number of matches.
func (s selection) resolve(ctx context.Context, c *Client, mbs *Mailboxes) ([]string, int, error) {
	switch {
	case len(s.IDs) > 0 && s.Filter != nil:
		return nil, 0, fmt.Errorf("give either ids or filter, not both")
	case len(s.IDs) > 0:
		return s.IDs, len(s.IDs), nil
	case s.Filter == nil || s.Filter.IsEmpty():
		return nil, 0, fmt.Errorf("give ids or a non-empty filter")
	}
	filter, err := s.Filter.ToJMAP(mbs)
	if err != nil {
		return nil, 0, err
	}
	return c.QueryIDs(ctx, filter, 0, clamp(s.Max, 1, 10000, 500))
}

func (t *tools) preview(ctx context.Context, ids []string, total int, mbs *Mailboxes, action string) (*mcp.CallToolResult, any, error) {
	sample := ids[:min(len(ids), 20)]
	emails, err := t.c.GetEmails(ctx, sample, summaryProps, nil)
	if err != nil {
		return nil, nil, err
	}
	out := struct {
		DryRun       bool           `json:"dry_run"`
		Action       string         `json:"action"`
		WouldAffect  int            `json:"would_affect"`
		TotalMatches int            `json:"total_matches"`
		Sample       []EmailSummary `json:"sample"`
	}{true, action, len(ids), total, make([]EmailSummary, len(emails))}
	for i, e := range emails {
		out.Sample[i] = summarize(e, mbs)
		out.Sample[i].Preview = ""
	}
	return jsonResult(out)
}

type bulkResult struct {
	Action       string            `json:"action"`
	Succeeded    int               `json:"succeeded"`
	Failed       map[string]string `json:"failed,omitempty"`
	TotalMatches int               `json:"total_matches"`
	Remaining    int               `json:"remaining_not_processed,omitempty"`
}

// ---- update_emails ----

type updateArgs struct {
	selection
	MarkRead          *bool  `json:"mark_read,omitempty" jsonschema:"true = mark read, false = mark unread"`
	Flagged           *bool  `json:"flagged,omitempty" jsonschema:"true = flag/star, false = unflag"`
	MoveTo            string `json:"move_to,omitempty" jsonschema:"Move to this mailbox, removing from all others (e.g. archive, inbox, Newsletters)"`
	AddToMailbox      string `json:"add_to_mailbox,omitempty" jsonschema:"Add this mailbox (label) keeping existing ones"`
	RemoveFromMailbox string `json:"remove_from_mailbox,omitempty" jsonschema:"Remove this mailbox (label); the email must remain in at least one mailbox"`
}

func (t *tools) updateEmails(ctx context.Context, _ *mcp.CallToolRequest, a updateArgs) (*mcp.CallToolResult, any, error) {
	if a.MoveTo != "" && (a.AddToMailbox != "" || a.RemoveFromMailbox != "") {
		return nil, nil, fmt.Errorf("move_to cannot be combined with add_to_mailbox/remove_from_mailbox")
	}
	mbs, err := t.c.Mailboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	patch := map[string]any{}
	var actions []string
	if a.MarkRead != nil {
		patch["keywords/$seen"] = nilIfFalse(*a.MarkRead)
		actions = append(actions, map[bool]string{true: "mark read", false: "mark unread"}[*a.MarkRead])
	}
	if a.Flagged != nil {
		patch["keywords/$flagged"] = nilIfFalse(*a.Flagged)
		actions = append(actions, map[bool]string{true: "flag", false: "unflag"}[*a.Flagged])
	}
	if a.MoveTo != "" {
		mb, err := mbs.Resolve(a.MoveTo)
		if err != nil {
			return nil, nil, err
		}
		patch["mailboxIds"] = map[string]bool{mb.ID: true}
		actions = append(actions, "move to "+mbs.Path(mb.ID))
	}
	if a.AddToMailbox != "" {
		mb, err := mbs.Resolve(a.AddToMailbox)
		if err != nil {
			return nil, nil, err
		}
		patch["mailboxIds/"+mb.ID] = true
		actions = append(actions, "add to "+mbs.Path(mb.ID))
	}
	if a.RemoveFromMailbox != "" {
		mb, err := mbs.Resolve(a.RemoveFromMailbox)
		if err != nil {
			return nil, nil, err
		}
		patch["mailboxIds/"+mb.ID] = nil
		actions = append(actions, "remove from "+mbs.Path(mb.ID))
	}
	if len(patch) == 0 {
		return nil, nil, fmt.Errorf("nothing to do: set mark_read, flagged, move_to, add_to_mailbox or remove_from_mailbox")
	}
	action := strings.Join(actions, ", ")

	ids, total, err := a.selection.resolve(ctx, t.c, mbs)
	if err != nil {
		return nil, nil, err
	}
	if a.DryRun {
		return t.preview(ctx, ids, total, mbs, action)
	}
	patches := make(map[string]map[string]any, len(ids))
	for _, id := range ids {
		patches[id] = patch
	}
	ok, failed, err := t.c.SetEmails(ctx, patches, nil)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(bulkResult{action, ok, failed, total, max(total-len(ids), 0)})
}

func nilIfFalse(b bool) any {
	if b {
		return true
	}
	return nil
}

// ---- delete_emails ----

type deleteArgs struct {
	selection
	Permanent bool `json:"permanent,omitempty" jsonschema:"Destroy irrevocably instead of moving to Trash"`
}

func (t *tools) deleteEmails(ctx context.Context, _ *mcp.CallToolRequest, a deleteArgs) (*mcp.CallToolResult, any, error) {
	mbs, err := t.c.Mailboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	trash := mbs.ByRole("trash")
	if !a.Permanent && trash == nil {
		return nil, nil, fmt.Errorf("no Trash mailbox found; use permanent=true to destroy")
	}
	action := "move to Trash"
	if a.Permanent {
		action = "permanently delete"
	}
	ids, total, err := a.selection.resolve(ctx, t.c, mbs)
	if err != nil {
		return nil, nil, err
	}
	if a.DryRun {
		return t.preview(ctx, ids, total, mbs, action)
	}
	var ok int
	var failed map[string]string
	if a.Permanent {
		ok, failed, err = t.c.SetEmails(ctx, nil, ids)
	} else {
		patches := make(map[string]map[string]any, len(ids))
		for _, id := range ids {
			patches[id] = map[string]any{"mailboxIds": map[string]bool{trash.ID: true}}
		}
		ok, failed, err = t.c.SetEmails(ctx, patches, nil)
	}
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(bulkResult{action, ok, failed, total, max(total-len(ids), 0)})
}

// ---- top_senders ----

type topSendersArgs struct {
	SearchFilter
	MaxEmails        int    `json:"max_emails,omitempty" jsonschema:"Analyze at most this many newest matching emails (default 2000, max 30000)"`
	Top              int    `json:"top,omitempty" jsonschema:"Number of senders to return (default 30, max 1000)"`
	MinCount         int    `json:"min_count,omitempty" jsonschema:"Only senders with at least this many emails"`
	MaxCount         int    `json:"max_count,omitempty" jsonschema:"Only senders with at most this many emails (find the long tail of rare senders)"`
	ExcludeBulk      bool   `json:"exclude_bulk,omitempty" jsonschema:"Skip emails with a List-Unsubscribe header (newsletters, marketing)"`
	ExcludeAutomated bool   `json:"exclude_automated,omitempty" jsonschema:"Skip senders whose address looks automated (noreply, notifications, newsletter, bounce, mailer-daemon...)"`
	GroupBy          string `json:"group_by,omitempty" jsonschema:"address (default) or domain; free-mail domains like gmail.com stay grouped per address"`
	SampleSubjects   int    `json:"sample_subjects,omitempty" jsonschema:"Include up to this many most recent distinct subjects per sender (max 10)"`
	ByYear           bool   `json:"by_year,omitempty" jsonschema:"Include per-sender email counts per year"`
}

var reAutomated = regexp.MustCompile(`(?i)(^|[.\-_+])(no-?reply|do-?not-?reply|donotreply|notifications?|notify|mailer-daemon|postmaster|bounces?|newsletters?|marketing|mailer)([.\-_+]|@)`)

var freeMailDomains = map[string]bool{
	"gmail.com": true, "googlemail.com": true, "wp.pl": true, "o2.pl": true, "onet.pl": true, "op.pl": true,
	"interia.pl": true, "poczta.onet.pl": true, "tlen.pl": true, "gazeta.pl": true, "yahoo.com": true,
	"hotmail.com": true, "outlook.com": true, "live.com": true, "icloud.com": true, "me.com": true,
	"fastmail.com": true, "fastmail.fm": true, "proton.me": true, "protonmail.com": true, "gmx.com": true, "gmx.de": true,
}

func senderKey(addr, groupBy string) string {
	addr = strings.ToLower(addr)
	if groupBy != "domain" {
		return addr
	}
	at := strings.LastIndexByte(addr, '@')
	if at < 0 || freeMailDomains[addr[at+1:]] {
		return addr
	}
	return addr[at+1:]
}

func (t *tools) topSenders(ctx context.Context, _ *mcp.CallToolRequest, a topSendersArgs) (*mcp.CallToolResult, any, error) {
	if a.GroupBy != "" && a.GroupBy != "address" && a.GroupBy != "domain" {
		return nil, nil, fmt.Errorf("group_by must be address or domain")
	}
	mbs, err := t.c.Mailboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	filter, err := a.SearchFilter.ToJMAP(mbs)
	if err != nil {
		return nil, nil, err
	}
	ids, total, err := t.c.QueryIDs(ctx, filter, 0, clamp(a.MaxEmails, 1, 30000, 2000))
	if err != nil {
		return nil, nil, err
	}
	props := []string{"id", "from", "keywords", "size", "receivedAt", "header:List-Unsubscribe:asURLs"}
	nSubjects := clamp(a.SampleSubjects, 0, 10, 0)
	if nSubjects > 0 {
		props = append(props, "subject", "mailboxIds")
	}
	emails, err := t.c.GetEmails(ctx, ids, props, nil)
	if err != nil {
		return nil, nil, err
	}
	type sender struct {
		Email          string         `json:"email"`
		Name           string         `json:"name,omitempty"`
		Addresses      int            `json:"addresses,omitempty"`
		Count          int            `json:"count"`
		Unread         int            `json:"unread"`
		SizeKB         int            `json:"size_kb"`
		First          string         `json:"first"`
		Latest         string         `json:"latest"`
		HasUnsubscribe bool           `json:"has_unsubscribe,omitempty"`
		Subjects       []string       `json:"subjects,omitempty"`
		Folders        []string       `json:"folders,omitempty"`
		Years          map[string]int `json:"years,omitempty"`

		addrs   map[string]bool
		folders map[string]int
	}
	agg := map[string]*sender{}
	skipped := 0
	// emails arrive newest first, so the first subjects seen are the most recent
	for _, e := range emails {
		addr, name := "(unknown)", ""
		if len(e.From) > 0 {
			addr, name = strings.ToLower(e.From[0].Email), e.From[0].Name
		}
		if (a.ExcludeBulk && len(e.ListUnsubscribe) > 0) || (a.ExcludeAutomated && reAutomated.MatchString(addr)) {
			skipped++
			continue
		}
		key := senderKey(addr, a.GroupBy)
		s, ok := agg[key]
		if !ok {
			s = &sender{Email: key, Name: name, First: e.ReceivedAt, addrs: map[string]bool{}, folders: map[string]int{}}
			agg[key] = s
		}
		s.addrs[addr] = true
		s.Count++
		if !e.Keywords["$seen"] {
			s.Unread++
		}
		s.SizeKB += (e.Size + 1023) / 1024
		if e.ReceivedAt > s.Latest {
			s.Latest = e.ReceivedAt
		}
		if e.ReceivedAt < s.First {
			s.First = e.ReceivedAt
		}
		if len(e.ListUnsubscribe) > 0 {
			s.HasUnsubscribe = true
		}
		if a.ByYear && len(e.ReceivedAt) >= 4 {
			if s.Years == nil {
				s.Years = map[string]int{}
			}
			s.Years[e.ReceivedAt[:4]]++
		}
		if nSubjects > 0 {
			if len(s.Subjects) < nSubjects && !slices.Contains(s.Subjects, e.Subject) {
				s.Subjects = append(s.Subjects, truncate(e.Subject, 90))
			}
			for _, f := range mbs.Names(e.MailboxIDs) {
				s.folders[f]++
			}
		}
	}
	list := make([]*sender, 0, len(agg))
	for _, s := range agg {
		if (a.MinCount > 0 && s.Count < a.MinCount) || (a.MaxCount > 0 && s.Count > a.MaxCount) {
			continue
		}
		if a.GroupBy == "domain" && len(s.addrs) > 1 {
			s.Addresses = len(s.addrs)
			s.Name = ""
		}
		for f := range s.folders {
			s.Folders = append(s.Folders, f)
		}
		sort.Slice(s.Folders, func(i, j int) bool { return s.folders[s.Folders[i]] > s.folders[s.Folders[j]] })
		s.Folders = s.Folders[:min(len(s.Folders), 3)]
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].Latest > list[j].Latest
	})
	matched := len(list)
	list = list[:min(len(list), clamp(a.Top, 1, 1000, 30))]
	return jsonResult(struct {
		Analyzed       int       `json:"analyzed"`
		TotalMatches   int       `json:"total_matches"`
		Skipped        int       `json:"skipped_bulk_or_automated,omitempty"`
		SendersMatched int       `json:"senders_matched"`
		Senders        []*sender `json:"senders"`
	}{len(emails), total, skipped, matched, list})
}

// ---- identities / sending ----

type Identity struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (t *tools) identities(ctx context.Context) ([]Identity, error) {
	if !t.c.HasCapability(ctx, capSubmission) {
		return nil, fmt.Errorf("the API token has no email submission scope; create a token with 'Email submission' access to send mail")
	}
	var res struct {
		List []Identity `json:"list"`
	}
	if err := t.c.Call1(ctx, "Identity/get", map[string]any{"ids": nil}, &res); err != nil {
		return nil, err
	}
	return res.List, nil
}

type listIdentitiesArgs struct{}

func (t *tools) listIdentities(ctx context.Context, _ *mcp.CallToolRequest, _ listIdentitiesArgs) (*mcp.CallToolResult, any, error) {
	ids, err := t.identities(ctx)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(ids)
}

// pickIdentity chooses the identity for a From address; wildcard identities (*@domain) match any address in that domain.
func pickIdentity(ids []Identity, from string) (Identity, EmailAddress, error) {
	if len(ids) == 0 {
		return Identity{}, EmailAddress{}, fmt.Errorf("no sending identities configured")
	}
	if from == "" {
		return ids[0], EmailAddress{Name: ids[0].Name, Email: ids[0].Email}, nil
	}
	addrs, err := parseAddrs([]string{from})
	if err != nil || len(addrs) != 1 {
		return Identity{}, EmailAddress{}, fmt.Errorf("invalid from address %q", from)
	}
	want := addrs[0]
	for _, id := range ids {
		if strings.EqualFold(id.Email, want.Email) {
			if want.Name == "" {
				want.Name = id.Name
			}
			return id, want, nil
		}
	}
	for _, id := range ids {
		if strings.HasPrefix(id.Email, "*@") && strings.HasSuffix(strings.ToLower(want.Email), strings.ToLower(id.Email[1:])) {
			return id, want, nil
		}
	}
	var avail []string
	for _, id := range ids {
		avail = append(avail, id.Email)
	}
	return Identity{}, EmailAddress{}, fmt.Errorf("no identity for %q; available: %s", from, strings.Join(avail, ", "))
}

type sendArgs struct {
	To             []string `json:"to,omitempty" jsonschema:"Recipients, e.g. 'Jan Kowalski <jan@example.com>' or 'jan@example.com'. Optional when replying."`
	Cc             []string `json:"cc,omitempty"`
	Bcc            []string `json:"bcc,omitempty"`
	Subject        string   `json:"subject,omitempty" jsonschema:"Subject; when replying defaults to 'Re: <original subject>'"`
	Body           string   `json:"body" jsonschema:"Plain-text body"`
	ReplyToEmailID string   `json:"reply_to_email_id,omitempty" jsonschema:"Id of the email being replied to (threads the reply correctly)"`
	ReplyAll       bool     `json:"reply_all,omitempty" jsonschema:"When replying, also Cc the original To/Cc recipients"`
	From           string   `json:"from,omitempty" jsonschema:"Sender address; must match an identity (see list_identities). Defaults to the primary identity."`
	DraftOnly      bool     `json:"draft_only,omitempty" jsonschema:"Save to Drafts without sending"`
}

func (t *tools) sendEmail(ctx context.Context, _ *mcp.CallToolRequest, a sendArgs) (*mcp.CallToolResult, any, error) {
	mbs, err := t.c.Mailboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	drafts, sent := mbs.ByRole("drafts"), mbs.ByRole("sent")
	if drafts == nil || sent == nil {
		return nil, nil, fmt.Errorf("drafts or sent mailbox not found")
	}
	idents, err := t.identities(ctx)
	if err != nil {
		return nil, nil, err
	}
	ident, from, err := pickIdentity(idents, a.From)
	if err != nil {
		return nil, nil, err
	}
	to, err := parseAddrs(a.To)
	if err != nil {
		return nil, nil, err
	}
	cc, err := parseAddrs(a.Cc)
	if err != nil {
		return nil, nil, err
	}
	bcc, err := parseAddrs(a.Bcc)
	if err != nil {
		return nil, nil, err
	}

	email := map[string]any{
		"mailboxIds": map[string]bool{drafts.ID: true},
		"keywords":   map[string]bool{"$draft": true, "$seen": true},
		"from":       []EmailAddress{from},
		"textBody":   []map[string]string{{"partId": "body", "type": "text/plain"}},
		"bodyValues": map[string]any{"body": map[string]string{"value": a.Body}},
	}
	subject := a.Subject

	var orig *Email
	if a.ReplyToEmailID != "" {
		es, err := t.c.GetEmails(ctx, []string{a.ReplyToEmailID}, []string{"id", "from", "to", "cc", "replyTo", "subject", "messageId", "references"}, nil)
		if err != nil {
			return nil, nil, err
		}
		if len(es) == 0 {
			return nil, nil, fmt.Errorf("email %q not found", a.ReplyToEmailID)
		}
		orig = &es[0]
		if len(to) == 0 {
			to = orig.ReplyTo
			if len(to) == 0 {
				to = orig.From
			}
		}
		if a.ReplyAll {
			seen := map[string]bool{strings.ToLower(from.Email): true}
			for _, x := range append(append([]EmailAddress{}, to...), cc...) {
				seen[strings.ToLower(x.Email)] = true
			}
			for _, x := range append(append([]EmailAddress{}, orig.To...), orig.Cc...) {
				if k := strings.ToLower(x.Email); !seen[k] && !ownAddress(idents, k) {
					seen[k] = true
					cc = append(cc, x)
				}
			}
		}
		if subject == "" {
			subject = orig.Subject
			if !strings.HasPrefix(strings.ToLower(subject), "re:") {
				subject = "Re: " + subject
			}
		}
		if len(orig.MessageID) > 0 {
			email["inReplyTo"] = orig.MessageID
			email["references"] = append(append([]string{}, orig.References...), orig.MessageID...)
		}
	}
	if len(to)+len(cc)+len(bcc) == 0 {
		return nil, nil, fmt.Errorf("no recipients")
	}
	email["subject"] = subject
	email["to"] = to
	if len(cc) > 0 {
		email["cc"] = cc
	}
	if len(bcc) > 0 {
		email["bcc"] = bcc
	}

	calls := []Invocation{{Name: "Email/set", ID: "d", Args: map[string]any{"create": map[string]any{"draft": email}}}}
	if !a.DraftOnly {
		calls = append(calls, Invocation{Name: "EmailSubmission/set", ID: "s", Args: map[string]any{
			"create": map[string]any{"sub": map[string]any{"identityId": ident.ID, "emailId": "#draft"}},
			"onSuccessUpdateEmail": map[string]any{"#sub": map[string]any{
				"mailboxIds/" + drafts.ID: nil,
				"mailboxIds/" + sent.ID:   true,
				"keywords/$draft":         nil,
			}},
		}})
	}
	res, err := t.c.Call(ctx, calls...)
	if err != nil {
		return nil, nil, err
	}
	var created SetResponse
	if err := res["d"].Decode(&created); err != nil {
		return nil, nil, err
	}
	if e, ok := created.NotCreated["draft"]; ok {
		return nil, nil, fmt.Errorf("creating email failed: %s %s", e.Type, e.Description)
	}
	var draftID string
	var c struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(created.Created["draft"], &c)
	draftID = c.ID

	summary := fmt.Sprintf("From: %s\nTo: %s\nCc: %s\nSubject: %s", from, joinAddrs(to), joinAddrs(cc), subject)
	if a.DraftOnly {
		return textResult(fmt.Sprintf("Draft saved (id %s).\n%s", draftID, summary))
	}
	var sub SetResponse
	if err := res["s"].Decode(&sub); err != nil {
		return nil, nil, fmt.Errorf("email saved as draft %s but submission failed: %w", draftID, err)
	}
	if e, ok := sub.NotCreated["sub"]; ok {
		return nil, nil, fmt.Errorf("email saved as draft %s but sending failed: %s %s", draftID, e.Type, e.Description)
	}
	if orig != nil {
		_, _, _ = t.c.SetEmails(ctx, map[string]map[string]any{orig.ID: {"keywords/$answered": true}}, nil)
	}
	return textResult(fmt.Sprintf("Sent (email id %s).\n%s", draftID, summary))
}

func ownAddress(idents []Identity, addr string) bool {
	for _, id := range idents {
		if strings.EqualFold(id.Email, addr) {
			return true
		}
	}
	return false
}

// ---- create_mailbox ----

type createMailboxArgs struct {
	Name   string `json:"name" jsonschema:"Name of the new mailbox"`
	Parent string `json:"parent,omitempty" jsonschema:"Optional parent mailbox (name, path or id)"`
}

func (t *tools) createMailbox(ctx context.Context, _ *mcp.CallToolRequest, a createMailboxArgs) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(a.Name) == "" {
		return nil, nil, fmt.Errorf("name is required")
	}
	create := map[string]any{"name": a.Name}
	if a.Parent != "" {
		mbs, err := t.c.Mailboxes(ctx)
		if err != nil {
			return nil, nil, err
		}
		p, err := mbs.Resolve(a.Parent)
		if err != nil {
			return nil, nil, err
		}
		create["parentId"] = p.ID
	}
	var res SetResponse
	if err := t.c.Call1(ctx, "Mailbox/set", map[string]any{"create": map[string]any{"new": create}}, &res); err != nil {
		return nil, nil, err
	}
	if e, ok := res.NotCreated["new"]; ok {
		return nil, nil, fmt.Errorf("creating mailbox failed: %s %s", e.Type, e.Description)
	}
	var c struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(res.Created["new"], &c)
	return textResult(fmt.Sprintf("Created mailbox %q (id %s)", a.Name, c.ID))
}
