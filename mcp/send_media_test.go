package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func newTestClient(t *testing.T) *client.Client {
	t.Helper()
	m := &MCPServer{server: server.NewMCPServer("test", "0", server.WithToolCapabilities(true))}
	m.registerTools()

	c, err := client.NewInProcessClient(m.server)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "0"}
	if _, err := c.Initialize(ctx, init); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func callSendMedia(t *testing.T, c *client.Client, args map[string]any) string {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = "send_media"
	req.Params.Arguments = args
	res, err := c.CallTool(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("expected an error result, got %+v", res.Content)
	}
	return res.Content[0].(mcp.TextContent).Text
}

func TestSendMediaIsListed(t *testing.T) {
	c := newTestClient(t)
	tools, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	got := strings.Join(names, ",")
	for _, want := range []string{"send_message", "send_media", "list_chats"} {
		if !strings.Contains(got, want) {
			t.Errorf("tool %s missing from %s", want, got)
		}
	}
}

func TestSendMediaNeedsExactlyOneSource(t *testing.T) {
	c := newTestClient(t)
	for _, args := range []map[string]any{
		{"chat_jid": "1@s.whatsapp.net"},
		{"chat_jid": "1@s.whatsapp.net", "url": "https://example.com/a.jpg", "base64_data": "AAAA"},
	} {
		if msg := callSendMedia(t, c, args); !strings.Contains(msg, "exactly one") {
			t.Errorf("args %v: unexpected error %q", args, msg)
		}
	}
}

func TestSendMediaRejectsBadBase64(t *testing.T) {
	c := newTestClient(t)
	msg := callSendMedia(t, c, map[string]any{"chat_jid": "1@s.whatsapp.net", "base64_data": "not base64!!"})
	if !strings.Contains(msg, "not valid base64") {
		t.Errorf("unexpected error %q", msg)
	}
}

func TestFetchMediaURLBlocksPrivateNetworks(t *testing.T) {
	t.Setenv("SEND_MEDIA_ALLOW_PRIVATE_URLS", "")
	for _, u := range []string{
		"http://127.0.0.1:8080/health",
		"http://localhost:8080/health",
		"http://192.168.1.1/",
		"http://10.0.0.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.100/",
		"http://[::1]:8080/",
	} {
		_, _, _, err := fetchMediaURL(context.Background(), u, 1024)
		if err == nil || !strings.Contains(err.Error(), "private network") {
			t.Errorf("%s: expected private network error, got %v", u, err)
		}
	}
	if _, _, _, err := fetchMediaURL(context.Background(), "file:///etc/passwd", 1024); err == nil {
		t.Error("file:// URL was accepted")
	}
}
