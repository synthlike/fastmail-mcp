package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	capCore       = "urn:ietf:params:jmap:core"
	capMail       = "urn:ietf:params:jmap:mail"
	capSubmission = "urn:ietf:params:jmap:submission"
)

// Client is a minimal JMAP client for Fastmail.
type Client struct {
	token      string
	sessionURL string
	http       *http.Client

	mu      sync.Mutex
	session *Session
}

type Session struct {
	APIURL          string                     `json:"apiUrl"`
	Username        string                     `json:"username"`
	PrimaryAccounts map[string]string          `json:"primaryAccounts"`
	Capabilities    map[string]json.RawMessage `json:"capabilities"`

	maxObjectsInSet int
	maxObjectsInGet int
}

func NewClient(token, sessionURL string) *Client {
	return &Client{
		token:      token,
		sessionURL: sessionURL,
		http:       &http.Client{Timeout: 60 * time.Second},
	}
}

func (c *Client) Session(ctx context.Context) (*Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != nil {
		return c.session, nil
	}
	var s Session
	if err := c.do(ctx, http.MethodGet, c.sessionURL, nil, &s); err != nil {
		return nil, fmt.Errorf("fetching JMAP session: %w", err)
	}
	if s.PrimaryAccounts[capMail] == "" {
		return nil, fmt.Errorf("JMAP session has no mail account; check the API token scopes")
	}
	var core struct {
		MaxObjectsInSet int `json:"maxObjectsInSet"`
		MaxObjectsInGet int `json:"maxObjectsInGet"`
	}
	_ = json.Unmarshal(s.Capabilities[capCore], &core)
	s.maxObjectsInSet = clamp(core.MaxObjectsInSet, 1, 500, 500)
	s.maxObjectsInGet = clamp(core.MaxObjectsInGet, 1, 500, 500)
	c.session = &s
	return c.session, nil
}

func clamp(v, lo, hi, def int) int {
	if v <= 0 {
		return def
	}
	return max(lo, min(v, hi))
}

func (c *Client) AccountID(ctx context.Context) (string, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return "", err
	}
	return s.PrimaryAccounts[capMail], nil
}

func (c *Client) HasCapability(ctx context.Context, name string) bool {
	s, err := c.Session(ctx)
	if err != nil {
		return false
	}
	_, ok := s.Capabilities[name]
	return ok
}

// Invocation is a single JMAP method call: [name, args, callId].
type Invocation struct {
	Name string
	Args map[string]any
	ID   string
}

func (i Invocation) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{i.Name, i.Args, i.ID})
}

// Response is a single JMAP method response.
type Response struct {
	Name string
	Args json.RawMessage
	ID   string
}

func (r *Response) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if len(raw) != 3 {
		return fmt.Errorf("malformed JMAP response: %s", b)
	}
	if err := json.Unmarshal(raw[0], &r.Name); err != nil {
		return err
	}
	r.Args = raw[1]
	return json.Unmarshal(raw[2], &r.ID)
}

// Decode unmarshals the response arguments, turning JMAP method errors into Go errors.
func (r Response) Decode(out any) error {
	if r.Name == "error" {
		var e struct {
			Type        string `json:"type"`
			Description string `json:"description"`
		}
		_ = json.Unmarshal(r.Args, &e)
		return fmt.Errorf("JMAP error in call %q: %s %s", r.ID, e.Type, e.Description)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(r.Args, out)
}

// Call sends a batch of method calls. The accountId is injected into every call.
func (c *Client) Call(ctx context.Context, calls ...Invocation) (map[string]Response, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return nil, err
	}
	using := []string{capCore, capMail}
	if _, ok := s.Capabilities[capSubmission]; ok {
		using = append(using, capSubmission)
	}
	for _, inv := range calls {
		if _, ok := inv.Args["accountId"]; !ok {
			inv.Args["accountId"] = s.PrimaryAccounts[capMail]
		}
	}
	req := map[string]any{"using": using, "methodCalls": calls}
	var resp struct {
		MethodResponses []Response `json:"methodResponses"`
	}
	if err := c.do(ctx, http.MethodPost, s.APIURL, req, &resp); err != nil {
		return nil, err
	}
	// Implicit responses (e.g. Email/set after EmailSubmission/set) share the
	// call ID, so key them by "id" for the first and "id:Name" for the rest.
	out := make(map[string]Response, len(resp.MethodResponses))
	for _, r := range resp.MethodResponses {
		if _, dup := out[r.ID]; dup {
			out[r.ID+":"+r.Name] = r
			continue
		}
		out[r.ID] = r
	}
	return out, nil
}

// Call1 performs a single method call and decodes its result.
func (c *Client) Call1(ctx context.Context, name string, args map[string]any, out any) error {
	res, err := c.Call(ctx, Invocation{Name: name, Args: args, ID: "0"})
	if err != nil {
		return err
	}
	r, ok := res["0"]
	if !ok {
		return fmt.Errorf("no response for %s", name)
	}
	return r.Decode(out)
}

func (c *Client) do(ctx context.Context, method, url string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: HTTP %d: %s", method, url, resp.StatusCode, truncate(string(b), 500))
	}
	return json.Unmarshal(b, out)
}

// SetError is a per-object error from a /set method.
type SetError struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

type SetResponse struct {
	Created      map[string]json.RawMessage `json:"created"`
	Updated      map[string]json.RawMessage `json:"updated"`
	Destroyed    []string                   `json:"destroyed"`
	NotCreated   map[string]SetError        `json:"notCreated"`
	NotUpdated   map[string]SetError        `json:"notUpdated"`
	NotDestroyed map[string]SetError        `json:"notDestroyed"`
}
