package main

import (
	"fmt"
	"html"
	"net/mail"
	"regexp"
	"strings"
)

var (
	reInvisible  = regexp.MustCompile(`(?is)<(script|style|head|title)\b[^>]*>.*?</(script|style|head|title)>|<!--.*?-->`)
	reLink       = regexp.MustCompile(`(?is)<a\b[^>]*?href\s*=\s*["']([^"']+)["'][^>]*>(.*?)</a>`)
	reListItem   = regexp.MustCompile(`(?i)<li\b[^>]*>`)
	reBlockBreak = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|tr|li|h[1-6]|table|blockquote|ul|ol)>`)
	reTag        = regexp.MustCompile(`<[^>]+>`)
	reHSpace     = regexp.MustCompile(`[ \t\x{00a0}\x{200b}\x{200c}\x{034f}]+`)
	reBlankLines = regexp.MustCompile(`\n[ \t]*(\n[ \t]*)+`)
)

// htmlToText is a deliberately simple HTML→text conversion that keeps link targets.
func htmlToText(s string) string {
	s = reInvisible.ReplaceAllString(s, "")
	s = reLink.ReplaceAllStringFunc(s, func(m string) string {
		sub := reLink.FindStringSubmatch(m)
		href := html.UnescapeString(sub[1])
		text := strings.TrimSpace(reTag.ReplaceAllString(sub[2], ""))
		if !strings.HasPrefix(href, "http") || strings.Contains(text, href) {
			return sub[2]
		}
		if text == "" {
			return ""
		}
		return fmt.Sprintf("%s [%s]", sub[2], href)
	})
	s = reListItem.ReplaceAllString(s, "\n• ")
	s = reBlockBreak.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = reHSpace.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	s = strings.Join(lines, "\n")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// emailBody renders the readable body of an email fetched with fetchTextBodyValues/fetchHTMLBodyValues.
func emailBody(e Email) string {
	var parts []string
	for _, p := range e.TextBody {
		v, ok := e.BodyValues[p.PartID]
		if !ok {
			continue
		}
		text := v.Value
		if strings.HasPrefix(p.Type, "text/html") {
			text = htmlToText(text)
		}
		if v.IsTruncated {
			text += "\n[… truncated by server]"
		}
		parts = append(parts, strings.TrimSpace(text))
	}
	return strings.Join(parts, "\n\n")
}

func parseAddrs(in []string) ([]EmailAddress, error) {
	var out []EmailAddress
	for _, s := range in {
		list, err := mail.ParseAddressList(s)
		if err != nil {
			return nil, fmt.Errorf("invalid address %q: %w", s, err)
		}
		for _, a := range list {
			out = append(out, EmailAddress{Name: a.Name, Email: a.Address})
		}
	}
	return out, nil
}
