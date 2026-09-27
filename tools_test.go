package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeJMAP is a tiny in-memory JMAP server that records method calls.
type fakeJMAP struct {
	calls []Invocation
}

func (f *fakeJMAP) start(t *testing.T) *Client {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.URL.Path == "/session" {
			json.NewEncoder(w).Encode(map[string]any{
				"apiUrl":          srv.URL + "/api",
				"username":        "me@x.com",
				"primaryAccounts": map[string]string{capMail: "acc1", capSubmission: "acc1"},
				"capabilities":    map[string]any{capCore: map[string]int{"maxObjectsInSet": 2, "maxObjectsInGet": 2}, capMail: map[string]any{}, capSubmission: map[string]any{}},
			})
			return
		}
		var req struct {
			MethodCalls [][]json.RawMessage `json:"methodCalls"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		var out [][]any
		for _, mc := range req.MethodCalls {
			var inv Invocation
			json.Unmarshal(mc[0], &inv.Name)
			json.Unmarshal(mc[1], &inv.Args)
			json.Unmarshal(mc[2], &inv.ID)
			f.calls = append(f.calls, inv)
			out = append(out, f.respond(inv)...)
		}
		json.NewEncoder(w).Encode(map[string]any{"methodResponses": out})
	}))
	t.Cleanup(srv.Close)
	return NewClient("tok", srv.URL+"/session")
}

var fakeEmails = map[string]map[string]any{
	"e1": {"id": "e1", "threadId": "t1", "mailboxIds": map[string]bool{"i": true}, "keywords": map[string]bool{},
		"from": []EmailAddress{{"Anna", "anna@example.com"}}, "to": []EmailAddress{{"", "me@x.com"}, {"", "bob@example.com"}},
		"subject": "Hello", "messageId": []string{"m1@example.com"}, "references": []string{"m0@example.com"},
		"textBody": []BodyPart{{PartID: "1", Type: "text/html"}}, "bodyValues": map[string]BodyValue{"1": {Value: "<p>Hi <b>there</b></p><a href=\"https://x.io/a\">link</a>"}}},
	"e2": {"id": "e2", "threadId": "t2", "mailboxIds": map[string]bool{"n": true}, "keywords": map[string]bool{"$seen": true},
		"from": []EmailAddress{{"News", "news@list.com"}}, "subject": "Weekly"},
	"e3": {"id": "e3", "threadId": "t3", "mailboxIds": map[string]bool{"n": true}, "keywords": map[string]bool{},
		"from": []EmailAddress{{"News", "News@list.com"}}, "subject": "Weekly 2", "header:List-Unsubscribe:asURLs": []string{"https://list.com/u"}},
}

func (f *fakeJMAP) respond(inv Invocation) [][]any {
	one := func(args any) [][]any { return [][]any{{inv.Name, args, inv.ID}} }
	switch inv.Name {
	case "Mailbox/get":
		return one(map[string]any{"list": []Mailbox{
			{ID: "i", Name: "Inbox", Role: "inbox"}, {ID: "a", Name: "Archive", Role: "archive"},
			{ID: "t", Name: "Trash", Role: "trash"}, {ID: "d", Name: "Drafts", Role: "drafts"},
			{ID: "s", Name: "Sent", Role: "sent"}, {ID: "n", Name: "Newsletters"},
			{ID: "w", Name: "Work"}, {ID: "wc", Name: "Clients", ParentID: "w"}, {ID: "pc", Name: "Clients", ParentID: "n"},
		}})
	case "Email/query":
		return one(map[string]any{"ids": []string{"e1", "e2", "e3"}, "total": 3})
	case "Email/get":
		var list []any
		for _, id := range inv.Args["ids"].([]any) {
			list = append(list, fakeEmails[id.(string)])
		}
		return one(map[string]any{"list": list})
	case "Thread/get":
		return one(map[string]any{"list": []any{map[string]any{"id": "t1", "emailIds": []string{"e1"}}}})
	case "Identity/get":
		return one(map[string]any{"list": []Identity{{"id1", "Me", "me@x.com"}, {"id2", "", "*@dom.com"}}})
	case "Email/set":
		updated := map[string]any{}
		if u, ok := inv.Args["update"].(map[string]any); ok {
			for id := range u {
				updated[id] = nil
			}
		}
		return one(map[string]any{"updated": updated, "created": map[string]any{"draft": map[string]string{"id": "new1"}}})
	case "EmailSubmission/set":
		return [][]any{
			{inv.Name, map[string]any{"created": map[string]any{"sub": map[string]string{"id": "sub1"}}}, inv.ID},
			{"Email/set", map[string]any{"updated": map[string]any{"new1": nil}}, inv.ID},
		}
	}
	return [][]any{{"error", map[string]string{"type": "unknownMethod"}, inv.ID}}
}

func (f *fakeJMAP) last(name string) Invocation {
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].Name == name {
			return f.calls[i]
		}
	}
	return Invocation{}
}

func resultText(t *testing.T) func(*mcp.CallToolResult, any, error) string {
	return func(res *mcp.CallToolResult, _ any, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestResolveMailbox(t *testing.T) {
	f := &fakeJMAP{}
	c := f.start(t)
	mbs, err := c.Mailboxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]string{"inbox": "i", "ARCHIVE": "a", "bin": "t", "work/clients": "wc", "Newsletters/Clients": "pc", "newsletters": "n", "wc": "wc"} {
		mb, err := mbs.Resolve(ref)
		if err != nil || mb.ID != want {
			t.Errorf("Resolve(%q) = %v, %v; want %s", ref, mb, err, want)
		}
	}
	if _, err := mbs.Resolve("Clients"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected ambiguity error, got %v", err)
	}
	if _, err := mbs.Resolve("spam"); err == nil {
		t.Error("expected not found for missing junk mailbox")
	}
}

func TestSearchFilter(t *testing.T) {
	f := &fakeJMAP{}
	tl := &tools{c: f.start(t)}
	txt := resultText(t)(tl.searchEmails(context.Background(), nil, searchArgs{SearchFilter: SearchFilter{From: "list.com", Unread: ptr(true), After: "2026-01-01"}}))
	if !strings.Contains(txt, `"total": 3`) || !strings.Contains(txt, `"Newsletters"`) {
		t.Errorf("unexpected output: %s", txt)
	}
	got := mustJSON(f.last("Email/query").Args["filter"])
	for _, want := range []string{`"operator":"AND"`, `{"inMailboxOtherThan":["t"]}`, `{"from":"list.com"}`, `{"notKeyword":"$seen"}`, `{"after":"2026-01-01T00:00:00Z"}`} {
		if !strings.Contains(got, want) {
			t.Errorf("filter %s missing %s", got, want)
		}
	}
}

func TestUpdateMoveByFilter(t *testing.T) {
	f := &fakeJMAP{}
	tl := &tools{c: f.start(t)}
	ctx := context.Background()

	if _, _, err := tl.updateEmails(ctx, nil, updateArgs{selection: selection{Filter: &SearchFilter{}}, MoveTo: "archive"}); err == nil {
		t.Error("empty filter must be rejected")
	}

	txt := resultText(t)(tl.updateEmails(ctx, nil, updateArgs{selection: selection{Filter: &SearchFilter{From: "list.com"}, DryRun: true}, MoveTo: "archive"}))
	if !strings.Contains(txt, `"would_affect": 3`) || f.last("Email/set").Name != "" {
		t.Errorf("dry run misbehaved: %s", txt)
	}

	txt = resultText(t)(tl.updateEmails(ctx, nil, updateArgs{selection: selection{Filter: &SearchFilter{From: "list.com"}}, MoveTo: "archive", MarkRead: ptr(true)}))
	if !strings.Contains(txt, `"succeeded": 3`) {
		t.Errorf("unexpected result: %s", txt)
	}
	var sets []Invocation
	for _, c := range f.calls {
		if c.Name == "Email/set" {
			sets = append(sets, c)
		}
	}
	if len(sets) != 2 { // maxObjectsInSet=2 → 2 chunks
		t.Fatalf("expected 2 chunked Email/set calls, got %d", len(sets))
	}
	if got := mustJSON(sets[0].Args["update"]); !strings.Contains(got, `"mailboxIds":{"a":true}`) || !strings.Contains(got, `"keywords/$seen":true`) {
		t.Errorf("bad patch: %s", got)
	}
}

func TestDeleteToTrash(t *testing.T) {
	f := &fakeJMAP{}
	tl := &tools{c: f.start(t)}
	resultText(t)(tl.deleteEmails(context.Background(), nil, deleteArgs{selection: selection{IDs: []string{"e2"}}}))
	if got := mustJSON(f.last("Email/set").Args["update"]); got != `{"e2":{"mailboxIds":{"t":true}}}` {
		t.Errorf("bad delete patch: %s", got)
	}
}

func TestReplyAll(t *testing.T) {
	f := &fakeJMAP{}
	tl := &tools{c: f.start(t)}
	txt := resultText(t)(tl.sendEmail(context.Background(), nil, sendArgs{Body: "Thanks!", ReplyToEmailID: "e1", ReplyAll: true}))
	if !strings.HasPrefix(txt, "Sent") {
		t.Fatalf("unexpected: %s", txt)
	}
	var create Invocation
	for _, c := range f.calls {
		if c.Name == "Email/set" && c.Args["create"] != nil {
			create = c
		}
	}
	draft := mustJSON(create.Args["create"])
	for _, want := range []string{`"subject":"Re: Hello"`, `"to":[{"email":"anna@example.com","name":"Anna"}]`,
		`"cc":[{"email":"bob@example.com"}]`, `"inReplyTo":["m1@example.com"]`, `"references":["m0@example.com","m1@example.com"]`,
		`"from":[{"email":"me@x.com","name":"Me"}]`} {
		if !strings.Contains(draft, want) {
			t.Errorf("draft %s missing %s", draft, want)
		}
	}
	sub := mustJSON(f.last("EmailSubmission/set").Args)
	if !strings.Contains(sub, `"identityId":"id1"`) || !strings.Contains(sub, `"mailboxIds/s":true`) || !strings.Contains(sub, `"mailboxIds/d":null`) {
		t.Errorf("bad submission: %s", sub)
	}
	if got := mustJSON(f.last("Email/set").Args["update"]); got != `{"e1":{"keywords/$answered":true}}` {
		t.Errorf("original not marked answered: %s", got)
	}
}

func TestPickIdentityWildcard(t *testing.T) {
	ids := []Identity{{"id1", "Me", "me@x.com"}, {"id2", "", "*@dom.com"}}
	id, from, err := pickIdentity(ids, "Shop <shop@dom.com>")
	if err != nil || id.ID != "id2" || from.Email != "shop@dom.com" {
		t.Errorf("got %v %v %v", id, from, err)
	}
	if _, _, err := pickIdentity(ids, "x@other.com"); err == nil {
		t.Error("expected error for unknown identity")
	}
}

func TestTopSendersAndGetEmail(t *testing.T) {
	f := &fakeJMAP{}
	tl := &tools{c: f.start(t)}
	ctx := context.Background()
	txt := resultText(t)(tl.topSenders(ctx, nil, topSendersArgs{}))
	if !strings.Contains(txt, `"email": "news@list.com",
      "name": "News",
      "count": 2,
      "unread": 1`) || !strings.Contains(txt, `"has_unsubscribe": true`) {
		t.Errorf("unexpected: %s", txt)
	}
	txt = resultText(t)(tl.getEmail(ctx, nil, getEmailArgs{ID: "e1"}))
	if !strings.Contains(txt, "Hi there\nlink [https://x.io/a]") || !strings.Contains(txt, "Flags: unread") {
		t.Errorf("unexpected: %s", txt)
	}
}

func TestTopSendersLongTail(t *testing.T) {
	f := &fakeJMAP{}
	tl := &tools{c: f.start(t)}
	txt := resultText(t)(tl.topSenders(context.Background(), nil, topSendersArgs{ExcludeBulk: true, GroupBy: "domain", MaxCount: 1, SampleSubjects: 2}))
	// e3 has List-Unsubscribe and is skipped; e1 (example.com) and e2 (list.com) remain with one email each
	for _, want := range []string{`"skipped_bulk_or_automated": 1`, `"senders_matched": 2`, `"email": "list.com"`, `"email": "example.com"`, `"Hello"`, `"Inbox"`} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %s in %s", want, txt)
		}
	}
}

func TestAutomatedAndDomainKey(t *testing.T) {
	for addr, want := range map[string]bool{
		"no-reply@x.com": true, "noreply-pl@service.decathlon.com": true, "notifications@github.com": true,
		"newsletter@kinonh.pl": true, "anna@example.com": false, "info@firma.pl": false, "julia.legowik@houseoftax.pl": false,
	} {
		if got := reAutomated.MatchString(addr); got != want {
			t.Errorf("reAutomated(%q) = %v, want %v", addr, got, want)
		}
	}
	if k := senderKey("Jan@Gmail.com", "domain"); k != "jan@gmail.com" {
		t.Errorf("free-mail should stay per address, got %s", k)
	}
	if k := senderKey("julia@houseoftax.pl", "domain"); k != "houseoftax.pl" {
		t.Errorf("got %s", k)
	}
}
