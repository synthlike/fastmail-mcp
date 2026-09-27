// Command fastmail-mcp is an MCP server exposing a Fastmail mailbox over JMAP.
package main

import (
	"context"
	"log"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultSessionURL = "https://api.fastmail.com/jmap/session"

func main() {
	log.SetOutput(os.Stderr)
	token := os.Getenv("FASTMAIL_API_TOKEN")
	if token == "" {
		log.Fatal("FASTMAIL_API_TOKEN is not set (create one in Fastmail: Settings → Privacy & Security → Integrations → API tokens)")
	}
	sessionURL := os.Getenv("FASTMAIL_SESSION_URL")
	if sessionURL == "" {
		sessionURL = defaultSessionURL
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "fastmail", Version: "0.1.0"}, nil)
	register(server, NewClient(token, sessionURL))
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}
