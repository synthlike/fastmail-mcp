package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

type EmailAddress struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

func (a EmailAddress) String() string {
	if a.Name == "" {
		return a.Email
	}
	return fmt.Sprintf("%s <%s>", a.Name, a.Email)
}

type Mailbox struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ParentID     string `json:"parentId"`
	Role         string `json:"role"`
	TotalEmails  int    `json:"totalEmails"`
	UnreadEmails int    `json:"unreadEmails"`
	SortOrder    int    `json:"sortOrder"`
}

// Mailboxes is the account's mailbox tree, indexed for name/role/path lookup.
type Mailboxes struct {
	List []Mailbox
	byID map[string]*Mailbox
}

func (c *Client) Mailboxes(ctx context.Context) (*Mailboxes, error) {
	var res struct {
		List []Mailbox `json:"list"`
	}
	err := c.Call1(ctx, "Mailbox/get", map[string]any{
		"ids":        nil,
		"properties": []string{"id", "name", "parentId", "role", "totalEmails", "unreadEmails", "sortOrder"},
	}, &res)
	if err != nil {
		return nil, err
	}
	m := &Mailboxes{List: res.List, byID: map[string]*Mailbox{}}
	for i := range m.List {
		m.byID[m.List[i].ID] = &m.List[i]
	}
	paths := make(map[string]string, len(m.List))
	for _, mb := range m.List {
		paths[mb.ID] = m.Path(mb.ID)
	}
	sort.SliceStable(m.List, func(i, j int) bool { return paths[m.List[i].ID] < paths[m.List[j].ID] })
	for i := range m.List {
		m.byID[m.List[i].ID] = &m.List[i]
	}
	return m, nil
}

// Path returns the slash-separated full name of a mailbox, e.g. "Work/Clients".
func (m *Mailboxes) Path(id string) string {
	var parts []string
	for seen := 0; id != "" && seen < 32; seen++ {
		mb, ok := m.byID[id]
		if !ok {
			break
		}
		parts = append([]string{mb.Name}, parts...)
		id = mb.ParentID
	}
	return strings.Join(parts, "/")
}

func (m *Mailboxes) ByRole(role string) *Mailbox {
	for i := range m.List {
		if m.List[i].Role == role {
			return &m.List[i]
		}
	}
	return nil
}

// Resolve finds a mailbox by id, role (inbox, archive, trash, junk, sent,
// drafts), full path or name. Matching is case-insensitive.
func (m *Mailboxes) Resolve(ref string) (*Mailbox, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("empty mailbox name")
	}
	if mb, ok := m.byID[ref]; ok {
		return mb, nil
	}
	lower := strings.ToLower(ref)
	aliases := map[string]string{"spam": "junk", "bin": "trash", "deleted": "trash"}
	role := lower
	if a, ok := aliases[lower]; ok {
		role = a
	}
	if mb := m.ByRole(role); mb != nil {
		return mb, nil
	}
	for i := range m.List {
		if strings.EqualFold(m.Path(m.List[i].ID), ref) {
			return &m.List[i], nil
		}
	}
	var matches []*Mailbox
	for i := range m.List {
		if strings.EqualFold(m.List[i].Name, ref) {
			matches = append(matches, &m.List[i])
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("mailbox %q not found; use list_mailboxes to see available ones", ref)
	default:
		var paths []string
		for _, mb := range matches {
			paths = append(paths, m.Path(mb.ID))
		}
		return nil, fmt.Errorf("mailbox %q is ambiguous: %s; use the full path", ref, strings.Join(paths, ", "))
	}
}

func (m *Mailboxes) Names(ids map[string]bool) []string {
	var out []string
	for id, ok := range ids {
		if ok {
			out = append(out, m.Path(id))
		}
	}
	sort.Strings(out)
	return out
}

// SearchFilter is the user-facing search criteria shared by several tools.
type SearchFilter struct {
	Mailbox             string `json:"mailbox,omitempty" jsonschema:"Mailbox name, full path (e.g. Work/Clients), role (inbox, archive, trash, junk, sent, drafts) or id"`
	From                string `json:"from,omitempty" jsonschema:"Match sender address or name (substring, e.g. linkedin.com)"`
	To                  string `json:"to,omitempty" jsonschema:"Match recipient address or name"`
	Subject             string `json:"subject,omitempty" jsonschema:"Match text in subject"`
	Text                string `json:"text,omitempty" jsonschema:"Full-text search across headers and body"`
	Body                string `json:"body,omitempty" jsonschema:"Match text in body only"`
	After               string `json:"after,omitempty" jsonschema:"Only emails received on/after this date (YYYY-MM-DD or RFC3339)"`
	Before              string `json:"before,omitempty" jsonschema:"Only emails received before this date (YYYY-MM-DD or RFC3339)"`
	Unread              *bool  `json:"unread,omitempty" jsonschema:"true = only unread, false = only read"`
	Flagged             *bool  `json:"flagged,omitempty" jsonschema:"true = only flagged/starred, false = only unflagged"`
	HasAttachment       *bool  `json:"has_attachment,omitempty" jsonschema:"Filter by presence of attachments"`
	MinSizeBytes        int    `json:"min_size_bytes,omitempty" jsonschema:"Only emails at least this large"`
	IncludeTrashAndSpam bool   `json:"include_trash_and_spam,omitempty" jsonschema:"When no mailbox is given, also search Trash and Spam (excluded by default)"`
}

func (f SearchFilter) IsEmpty() bool {
	return f.Mailbox == "" && f.From == "" && f.To == "" && f.Subject == "" && f.Text == "" &&
		f.Body == "" && f.After == "" && f.Before == "" && f.Unread == nil && f.Flagged == nil &&
		f.HasAttachment == nil && f.MinSizeBytes == 0
}

func (f SearchFilter) ToJMAP(mbs *Mailboxes) (any, error) {
	var conds []map[string]any
	add := func(k string, v any) { conds = append(conds, map[string]any{k: v}) }

	if f.Mailbox != "" {
		mb, err := mbs.Resolve(f.Mailbox)
		if err != nil {
			return nil, err
		}
		add("inMailbox", mb.ID)
	} else if !f.IncludeTrashAndSpam {
		var excl []string
		for _, role := range []string{"trash", "junk"} {
			if mb := mbs.ByRole(role); mb != nil {
				excl = append(excl, mb.ID)
			}
		}
		if len(excl) > 0 {
			add("inMailboxOtherThan", excl)
		}
	}
	for k, v := range map[string]string{"from": f.From, "to": f.To, "subject": f.Subject, "text": f.Text, "body": f.Body} {
		if v != "" {
			add(k, v)
		}
	}
	if f.After != "" {
		t, err := parseDate(f.After)
		if err != nil {
			return nil, err
		}
		add("after", t)
	}
	if f.Before != "" {
		t, err := parseDate(f.Before)
		if err != nil {
			return nil, err
		}
		add("before", t)
	}
	if f.Unread != nil {
		if *f.Unread {
			add("notKeyword", "$seen")
		} else {
			add("hasKeyword", "$seen")
		}
	}
	if f.Flagged != nil {
		if *f.Flagged {
			add("hasKeyword", "$flagged")
		} else {
			add("notKeyword", "$flagged")
		}
	}
	if f.HasAttachment != nil {
		add("hasAttachment", *f.HasAttachment)
	}
	if f.MinSizeBytes > 0 {
		add("minSize", f.MinSizeBytes)
	}

	switch len(conds) {
	case 0:
		return nil, nil
	case 1:
		return conds[0], nil
	default:
		return map[string]any{"operator": "AND", "conditions": conds}, nil
	}
}

func parseDate(s string) (string, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05Z"), nil
		}
	}
	return "", fmt.Errorf("invalid date %q; use YYYY-MM-DD or RFC3339", s)
}

type BodyPart struct {
	PartID      string `json:"partId"`
	BlobID      string `json:"blobId"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	Size        int    `json:"size"`
	Disposition string `json:"disposition"`
}

type BodyValue struct {
	Value       string `json:"value"`
	IsTruncated bool   `json:"isTruncated"`
}

// Email mirrors the JMAP Email object (only the properties we request).
type Email struct {
	ID              string               `json:"id"`
	ThreadID        string               `json:"threadId"`
	MailboxIDs      map[string]bool      `json:"mailboxIds"`
	Keywords        map[string]bool      `json:"keywords"`
	From            []EmailAddress       `json:"from"`
	To              []EmailAddress       `json:"to"`
	Cc              []EmailAddress       `json:"cc"`
	Bcc             []EmailAddress       `json:"bcc"`
	ReplyTo         []EmailAddress       `json:"replyTo"`
	Subject         string               `json:"subject"`
	ReceivedAt      string               `json:"receivedAt"`
	SentAt          string               `json:"sentAt"`
	Preview         string               `json:"preview"`
	Size            int                  `json:"size"`
	HasAttachment   bool                 `json:"hasAttachment"`
	MessageID       []string             `json:"messageId"`
	InReplyTo       []string             `json:"inReplyTo"`
	References      []string             `json:"references"`
	TextBody        []BodyPart           `json:"textBody"`
	Attachments     []BodyPart           `json:"attachments"`
	BodyValues      map[string]BodyValue `json:"bodyValues"`
	ListUnsubscribe []string             `json:"header:List-Unsubscribe:asURLs"`
}

var summaryProps = []string{"id", "threadId", "mailboxIds", "keywords", "from", "to", "subject", "receivedAt", "preview", "size", "hasAttachment"}

var fullProps = []string{"id", "threadId", "mailboxIds", "keywords", "from", "to", "cc", "bcc", "replyTo", "subject",
	"receivedAt", "sentAt", "size", "hasAttachment", "messageId", "inReplyTo", "references", "textBody", "attachments",
	"bodyValues", "header:List-Unsubscribe:asURLs"}

// EmailSummary is the compact representation returned by search tools.
type EmailSummary struct {
	ID            string   `json:"id"`
	ThreadID      string   `json:"thread_id"`
	ReceivedAt    string   `json:"received_at"`
	From          string   `json:"from"`
	To            string   `json:"to,omitempty"`
	Subject       string   `json:"subject"`
	Preview       string   `json:"preview,omitempty"`
	Mailboxes     []string `json:"mailboxes"`
	Unread        bool     `json:"unread,omitempty"`
	Flagged       bool     `json:"flagged,omitempty"`
	HasAttachment bool     `json:"has_attachment,omitempty"`
	SizeKB        int      `json:"size_kb"`
}

func summarize(e Email, mbs *Mailboxes) EmailSummary {
	return EmailSummary{
		ID:            e.ID,
		ThreadID:      e.ThreadID,
		ReceivedAt:    e.ReceivedAt,
		From:          joinAddrs(e.From),
		To:            joinAddrs(e.To),
		Subject:       e.Subject,
		Preview:       e.Preview,
		Mailboxes:     mbs.Names(e.MailboxIDs),
		Unread:        !e.Keywords["$seen"],
		Flagged:       e.Keywords["$flagged"],
		HasAttachment: e.HasAttachment,
		SizeKB:        (e.Size + 1023) / 1024,
	}
}

func joinAddrs(as []EmailAddress) string {
	s := make([]string, len(as))
	for i, a := range as {
		s[i] = a.String()
	}
	return strings.Join(s, ", ")
}

// QueryIDs returns up to limit matching email IDs (newest first) and the total match count.
func (c *Client) QueryIDs(ctx context.Context, filter any, position, limit int) ([]string, int, error) {
	var ids []string
	total := 0
	for len(ids) < limit {
		args := map[string]any{
			"sort":           []map[string]any{{"property": "receivedAt", "isAscending": false}},
			"position":       position + len(ids),
			"limit":          min(limit-len(ids), 1000),
			"calculateTotal": true,
		}
		if filter != nil {
			args["filter"] = filter
		}
		var res struct {
			IDs   []string `json:"ids"`
			Total int      `json:"total"`
		}
		if err := c.Call1(ctx, "Email/query", args, &res); err != nil {
			return nil, 0, err
		}
		total = res.Total
		ids = append(ids, res.IDs...)
		if len(res.IDs) == 0 || position+len(ids) >= total {
			break
		}
	}
	return ids, total, nil
}

// GetEmails fetches emails by ID in chunks, preserving input order.
func (c *Client) GetEmails(ctx context.Context, ids []string, props []string, extra map[string]any) ([]Email, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Email, len(ids))
	for _, chunk := range chunks(ids, s.maxObjectsInGet) {
		args := map[string]any{"ids": chunk, "properties": props}
		for k, v := range extra {
			args[k] = v
		}
		var res struct {
			List []Email `json:"list"`
		}
		if err := c.Call1(ctx, "Email/get", args, &res); err != nil {
			return nil, err
		}
		for _, e := range res.List {
			byID[e.ID] = e
		}
	}
	out := make([]Email, 0, len(ids))
	for _, id := range ids {
		if e, ok := byID[id]; ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// SetEmails applies patches (or destroys) in chunks and reports per-ID failures.
func (c *Client) SetEmails(ctx context.Context, patches map[string]map[string]any, destroy []string) (ok int, failed map[string]string, err error) {
	s, err := c.Session(ctx)
	if err != nil {
		return 0, nil, err
	}
	failed = map[string]string{}
	ids := make([]string, 0, len(patches))
	for id := range patches {
		ids = append(ids, id)
	}
	for _, chunk := range chunks(ids, s.maxObjectsInSet) {
		update := map[string]any{}
		for _, id := range chunk {
			update[id] = patches[id]
		}
		var res SetResponse
		if err := c.Call1(ctx, "Email/set", map[string]any{"update": update}, &res); err != nil {
			return ok, failed, err
		}
		ok += len(res.Updated)
		for id, e := range res.NotUpdated {
			failed[id] = strings.TrimSpace(e.Type + " " + e.Description)
		}
	}
	for _, chunk := range chunks(destroy, s.maxObjectsInSet) {
		var res SetResponse
		if err := c.Call1(ctx, "Email/set", map[string]any{"destroy": chunk}, &res); err != nil {
			return ok, failed, err
		}
		ok += len(res.Destroyed)
		for id, e := range res.NotDestroyed {
			failed[id] = strings.TrimSpace(e.Type + " " + e.Description)
		}
	}
	return ok, failed, nil
}

func chunks[T any](s []T, n int) [][]T {
	var out [][]T
	for len(s) > 0 {
		k := min(n, len(s))
		out = append(out, s[:k])
		s = s[k:]
	}
	return out
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
