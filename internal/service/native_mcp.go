package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"claude2api"
	"claude2api/internal/utils"
)

// MCPConfig is supplied by the authenticated API caller. Credentials are only
// sent to this URL and are never included in tools sent to Claude.ai.
type MCPConfig struct {
	Name       string
	URL        string
	Token      string
	Headers    map[string]string
	Allowed    []string
	Restricted bool
	Disabled   map[string]bool
}

type nativeMCP struct {
	mu               sync.Mutex
	config           MCPConfig
	client           *http.Client
	session, version string
	sequence         int
}
type nativeMCPTool struct {
	connection *nativeMCP
	name       string
}

func (t *nativeMCPTool) Identity() string {
	b, _ := json.Marshal(t.connection.config)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]) + ":" + t.name
}
func (t *nativeMCPTool) ServerName() string { return t.connection.config.Name }
func (t *nativeMCPTool) ToolName() string   { return t.name }
func (t *nativeMCPTool) Call(ctx context.Context, arguments json.RawMessage) (any, bool, error) {
	t.connection.mu.Lock()
	defer t.connection.mu.Unlock()
	var result struct {
		Content    []map[string]any `json:"content"`
		IsError    bool             `json:"isError"`
		Structured json.RawMessage  `json:"structuredContent"`
	}
	err := t.connection.rpc(ctx, "tools/call", map[string]any{"name": t.name, "arguments": arguments}, &result)
	if err != nil {
		return nil, true, err
	}
	if len(result.Structured) > 0 && string(result.Structured) != "null" && !hasMCPStructuredText(result.Content, result.Structured) {
		result.Content = append(result.Content, map[string]any{"type": "text", "text": string(result.Structured)})
	}
	// MCP resource links/embedded resources are not Anthropic content blocks.
	// Preserve their data in a text result rather than send an invalid block.
	for i, b := range result.Content {
		if b["type"] == "image" {
			result.Content[i] = map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": b["mimeType"], "data": b["data"]}}
		} else if b["type"] != "text" {
			raw, _ := json.Marshal(b)
			result.Content[i] = map[string]any{"type": "text", "text": string(raw)}
		}
	}
	if result.Content == nil {
		result.Content = []map[string]any{}
	}
	return result.Content, result.IsError, nil
}

// MCP servers can include the structured result as plain text for older clients.
// Keep that original block. Text with annotations can have a different audience.
func hasMCPStructuredText(content []map[string]any, structured json.RawMessage) bool {
	var canonical, candidate bytes.Buffer
	for _, block := range content {
		value, ok := block["text"].(string)
		if !ok || block["type"] != "text" || len(block) != 2 {
			continue
		}
		if value == string(structured) {
			return true
		}
		value = strings.Trim(value, " \t\r\n")
		if len(value) == 0 || value[0] != structured[0] {
			continue
		}
		// Compare only JSON whitespace differences. Preserve quoted text,
		// field order, repeated keys and the original numeric literals.
		if canonical.Len() == 0 {
			if err := json.Compact(&canonical, structured); err != nil {
				return false
			}
		}
		candidate.Reset()
		if json.Compact(&candidate, []byte(value)) == nil && bytes.Equal(candidate.Bytes(), canonical.Bytes()) {
			return true
		}
	}
	return false
}

func newMCPClient() *http.Client {
	transport := &http.Transport{TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second}
	transport.DialContext = utils.DialPublic
	return &http.Client{Transport: transport, Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return fmt.Errorf("MCP redirects are not allowed") }}
}

func DiscoverMCP(ctx context.Context, cfg MCPConfig) ([]map[string]any, map[string]ManagedNativeTool, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, nil, fmt.Errorf("MCP server requires an HTTPS URL without userinfo or fragment")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !utils.PublicAddress(ip) {
		return nil, nil, fmt.Errorf("MCP requires a public HTTPS endpoint")
	}
	return discoverMCP(ctx, cfg, newMCPClient())
}

func discoverMCP(ctx context.Context, cfg MCPConfig, client *http.Client) ([]map[string]any, map[string]ManagedNativeTool, error) {
	connection := &nativeMCP{config: cfg, client: client, version: "2025-03-26"}
	var initialized struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := connection.rpc(ctx, "initialize", map[string]any{"protocolVersion": connection.version, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "native-web-gateway", "version": strings.TrimLeft(strings.TrimSpace(claude2api.Version), "vV")}}, &initialized); err != nil {
		return nil, nil, err
	}
	if initialized.ProtocolVersion != "" {
		connection.version = initialized.ProtocolVersion
	}
	if err := connection.rpc(ctx, "notifications/initialized", map[string]any{}, nil); err != nil {
		return nil, nil, err
	}
	tools := []map[string]any{}
	handlers := map[string]ManagedNativeTool{}
	cursor := ""
	for page := 0; page < 8; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var result struct {
			Tools []struct {
				Name, Description string
				InputSchema       map[string]any `json:"inputSchema"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := connection.rpc(ctx, "tools/list", params, &result); err != nil {
			return nil, nil, err
		}
		for _, tool := range result.Tools {
			if cfg.Disabled[tool.Name] {
				continue
			}
			allowed := !cfg.Restricted
			for _, name := range cfg.Allowed {
				if name == tool.Name {
					allowed = true
				}
			}
			if !allowed {
				continue
			}
			if tool.Name == "" || tool.InputSchema["type"] != "object" {
				return nil, nil, fmt.Errorf("MCP tool requires a name and object inputSchema")
			}
			sum := sha256.Sum256([]byte(cfg.Name + "\x00" + tool.Name))
			name := "mcp_" + hex.EncodeToString(sum[:12])
			if handlers[name] != nil {
				return nil, nil, fmt.Errorf("duplicate MCP tool")
			}
			tools = append(tools, map[string]any{"name": name, "description": cfg.Name + " / " + tool.Name + ": " + tool.Description, "input_schema": tool.InputSchema})
			handlers[name] = &nativeMCPTool{connection: connection, name: tool.Name}
			if len(tools) > 128 {
				return nil, nil, fmt.Errorf("MCP tool limit exceeded")
			}
		}
		cursor = result.NextCursor
		if cursor == "" {
			sort.Slice(tools, func(i, j int) bool { return tools[i]["name"].(string) < tools[j]["name"].(string) })
			return tools, handlers, nil
		}
	}
	return nil, nil, fmt.Errorf("MCP tool pagination limit exceeded")
}

func (m *nativeMCP) rpc(ctx context.Context, method string, params any, result any) error {
	m.sequence++
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if result != nil {
		message["id"] = m.sequence
	}
	data, _ := json.Marshal(message)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.config.URL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid MCP request")
	}
	for key, value := range m.config.Headers {
		switch strings.ToLower(key) {
		case "host", "content-length", "connection", "transfer-encoding", "cookie":
			return fmt.Errorf("unsupported MCP header")
		}
		req.Header.Set(key, value)
	}
	if m.config.Token != "" {
		req.Header.Set("Authorization", "Bearer "+m.config.Token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", m.version)
	if m.session != "" {
		req.Header.Set("Mcp-Session-Id", m.session)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("MCP connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("MCP HTTP %d", resp.StatusCode)
	}
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" {
		m.session = session
	}
	if result == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	decode := func(data []byte) (bool, error) {
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(data, &envelope) != nil {
			return false, fmt.Errorf("invalid MCP JSON response")
		}
		if string(envelope.ID) != fmt.Sprint(m.sequence) {
			return false, nil
		}
		if len(envelope.Error) > 0 && string(envelope.Error) != "null" {
			return true, fmt.Errorf("MCP returned a JSON-RPC error")
		}
		if len(envelope.Result) == 0 {
			return true, fmt.Errorf("missing MCP result")
		}
		decoder := json.NewDecoder(bytes.NewReader(envelope.Result))
		decoder.UseNumber()
		return true, decoder.Decode(result)
	}
	const maxResponseBytes = 4 << 20
	if kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); kind == "text/event-stream" {
		body := &io.LimitedReader{R: resp.Body, N: maxResponseBytes + 1}
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 4096), maxResponseBytes+1)
		var data []byte
		flush := func() (bool, error) {
			payload := bytes.TrimSpace(data)
			data = data[:0]
			if len(payload) == 0 {
				return false, nil
			}
			return decode(payload)
		}
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 && len(data) > 0 {
				done, e := flush()
				if e != nil || done {
					return e
				}
			} else if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(data, bytes.TrimPrefix(d, []byte(" "))...)
				data = append(data, '\n')
			}
		}
		if body.N == 0 || scanner.Err() != nil {
			return fmt.Errorf("MCP response too large or interrupted")
		}
		// Some finite HTTP responses end immediately after the last data
		// line. Accept only a complete envelope with the expected RPC ID.
		if matched, err := flush(); matched || err != nil {
			return err
		}
		return fmt.Errorf("MCP stream ended without a matching result")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		return fmt.Errorf("MCP response too large or interrupted")
	}
	done, err := decode(body)
	if err != nil {
		return err
	}
	if !done {
		return fmt.Errorf("MCP response ID mismatch")
	}
	return nil
}
