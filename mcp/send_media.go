package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"syscall"
	"time"

	"whatsapp-mcp/config"
	"whatsapp-mcp/paths"
	"whatsapp-mcp/whatsapp"

	"github.com/mark3labs/mcp-go/mcp"
)

// sendMediaMaxBytes is the largest file send_media accepts (SEND_MEDIA_MAX_SIZE_MB, default 64).
func sendMediaMaxBytes() int64 {
	return config.GetEnvInt64("SEND_MEDIA_MAX_SIZE_MB", 64) * 1024 * 1024
}

// handleSendMedia handles the send_media tool request.
func (m *MCPServer) handleSendMedia(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	chatJID, err := request.RequireString("chat_jid")
	if err != nil {
		return mcp.NewToolResultError("chat_jid parameter is required"), nil
	}

	srcURL := strings.TrimSpace(request.GetString("url", ""))
	b64 := strings.TrimSpace(request.GetString("base64_data", ""))
	mediaMsgID := strings.TrimSpace(request.GetString("media_message_id", ""))

	given := 0
	for _, s := range []string{srcURL, b64, mediaMsgID} {
		if s != "" {
			given++
		}
	}
	if given != 1 {
		return mcp.NewToolResultError("give exactly one of url, base64_data or media_message_id"), nil
	}

	out := whatsapp.OutgoingMedia{
		MimeType:  request.GetString("mime_type", ""),
		FileName:  request.GetString("file_name", ""),
		Caption:   request.GetString("caption", ""),
		Kind:      request.GetString("media_type", ""),
		VoiceNote: request.GetBool("voice_note", false),
	}

	limit := sendMediaMaxBytes()
	switch {
	case srcURL != "":
		data, ctype, name, err := fetchMediaURL(ctx, srcURL, limit)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("could not fetch url: %v", err)), nil
		}
		out.Data = data
		if out.MimeType == "" {
			out.MimeType = ctype
		}
		if out.FileName == "" {
			out.FileName = name
		}
	case b64 != "":
		// accept a data: URL as well as bare base64
		if strings.HasPrefix(b64, "data:") {
			if i := strings.Index(b64, ","); i > 0 {
				header := b64[5:i]
				if out.MimeType == "" {
					out.MimeType = strings.SplitN(header, ";", 2)[0]
				}
				b64 = b64[i+1:]
			}
		}
		if int64(base64.StdEncoding.DecodedLen(len(b64))) > limit+3 {
			return mcp.NewToolResultError(fmt.Sprintf("file is larger than %d MB", limit/1024/1024)), nil
		}
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(b64, "="))
		}
		if err != nil {
			return mcp.NewToolResultError("base64_data is not valid base64"), nil
		}
		out.Data = data
	case mediaMsgID != "":
		meta, err := m.mediaStore.GetMediaMetadata(mediaMsgID)
		if err != nil || meta == nil {
			return mcp.NewToolResultError(fmt.Sprintf("no media found for message %s", mediaMsgID)), nil
		}
		if meta.FilePath == "" || meta.DownloadStatus != "downloaded" {
			return mcp.NewToolResultError(fmt.Sprintf("media of message %s is not stored locally (status: %s)", mediaMsgID, meta.DownloadStatus)), nil
		}
		data, err := os.ReadFile(paths.GetMediaPath(meta.FilePath))
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("could not read stored media: %v", err)), nil
		}
		out.Data = data
		if out.MimeType == "" {
			out.MimeType = meta.MimeType
		}
		if out.FileName == "" {
			out.FileName = meta.FileName
		}
	}

	if int64(len(out.Data)) > limit {
		return mcp.NewToolResultError(fmt.Sprintf("file is larger than %d MB", limit/1024/1024)), nil
	}

	if !m.wa.IsLoggedIn() {
		return mcp.NewToolResultError("WhatsApp is not connected"), nil
	}

	sent, err := m.wa.SendMediaMessage(ctx, chatJID, out)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to send media: %v", err)), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf("Sent %s (%s, %d KB) to %s, message ID %s",
		sent.Kind, sent.MimeType, (sent.Size+1023)/1024, chatJID, sent.MessageID)), nil
}

// fetchMediaURL downloads a file over http(s). Unless SEND_MEDIA_ALLOW_PRIVATE_URLS is
// set, it refuses addresses on the local network, so a tool call cannot be used to read
// internal services and send their contents to a chat.
func fetchMediaURL(ctx context.Context, raw string, limit int64) (data []byte, contentType, fileName string, err error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", "", fmt.Errorf("only http and https URLs are supported")
	}

	allowPrivate := config.GetEnvBool("SEND_MEDIA_ALLOW_PRIVATE_URLS", false)
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			if allowPrivate {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
				ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() ||
				isCGNAT(ip) {
				return fmt.Errorf("address %s is on a private network", host)
			}
			return nil
		},
	}
	client := &http.Client{
		Timeout: 2 * time.Minute,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("redirect to a non-http URL")
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", "", err
	}
	req.Header.Set("User-Agent", "whatsapp-mcp")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, "", "", fmt.Errorf("file is larger than %d MB", limit/1024/1024)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, "", "", err
	}
	if int64(len(data)) > limit {
		return nil, "", "", fmt.Errorf("file is larger than %d MB", limit/1024/1024)
	}

	contentType = strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil && params["filename"] != "" {
			fileName = path.Base(params["filename"])
		}
	}
	if fileName == "" {
		if base := path.Base(resp.Request.URL.Path); base != "/" && base != "." {
			fileName = base
		}
	}
	return data, contentType, fileName, nil
}

// isCGNAT reports whether ip is in 100.64.0.0/10 (carrier-grade NAT, also used by Tailscale).
func isCGNAT(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 100 && ip4[1]&0xc0 == 64
}
