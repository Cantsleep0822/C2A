package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	fhttp "github.com/bogdanfinn/fhttp"
)

// Derive scope from the completion's declarations. A read-only
// subagent and a session with remote MCP tools still use the client's files.
// A server-only WebSearch request is a separate operation.
func (r *NativeRequest) clientWorkspace() bool {
	if r.ContainerID != "" {
		return false
	}
	if r.NoTools || r.workflowReplyOnly {
		return true
	}
	if len(r.Tools) == 0 {
		return false
	}
	cli := r.ClaudeCode || IsClaudeCodeInstructions(r.System)
	local := false
	for _, tool := range r.Tools {
		typ, _ := tool["type"].(string)
		family, server := BuiltinToolKind(typ)
		if family == "code_execution" || dynamicBrowser(typ) && !directCallers(tool) {
			return false
		}
		if !server && (cli || family == "bash" || family == "text_editor" || family == "computer") {
			local = true
		}
	}
	return local
}

// These are private conversation preferences, not Messages API options.
// A successful HTTP request alone is not proof the settings were applied.
const webCodeSetting = "enabled_monkeys_in_a_barrel"

func workspaceSettings(r NativeRequest) map[string]any {
	settings := map[string]any{
		webCodeSetting:                   false,
		"preview_feature_uses_artifacts": false,
		"enabled_artifacts_attachments":  false,
		"enabled_web_search":             false,
	}
	for _, tool := range r.Tools {
		typ, _ := tool["type"].(string)
		if family, _ := BuiltinToolKind(typ); family == "web_search" || family == "web_fetch" {
			delete(settings, "enabled_web_search")
			break
		}
	}
	return settings
}

func (c webConversation) workspaceStatus(want map[string]any) string {
	if string(c.Wiggle) == "true" {
		return "mismatch"
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal(c.Settings, &settings) != nil {
		return "requested"
	}
	status := "confirmed"
	for key := range want {
		switch string(settings[key]) {
		case "false":
		case "true":
			return "mismatch"
		default:
			status = "requested"
		}
	}
	return status
}

func workspaceSettingsRejected(err error) bool {
	e, ok := err.(*NativeError)
	return ok && (e.Status == http.StatusBadRequest || e.Status == http.StatusUnprocessableEntity) &&
		e.upstreamLabel == "invalid_request_error"
}

func (b *claudeNativeBackend) configureWorkspace(ctx context.Context, r NativeRequest, local bool) error {
	if local == (b.workspaceStatus != "") {
		return nil
	}
	if !local {
		// Only an explicit request for hosted execution may turn it back on.
		// Never enable capabilities on an ordinary follow-up without tools.
		if !r.requestsHostedExecution() {
			return nil
		}
		if b.workspaceStatus == "unsupported" {
			b.workspaceStatus = ""
			return nil
		}
		body, err := b.send(ctx, "", map[string]any{"settings": map[string]any{webCodeSetting: true}}, false, fhttp.MethodPut)
		if err != nil {
			return err
		}
		body.Close()
		b.workspaceStatus = ""
		return nil
	}
	settings := workspaceSettings(r)
	update := func() (io.ReadCloser, error) {
		return b.send(ctx, "", map[string]any{"settings": settings}, false, fhttp.MethodPut)
	}
	body, err := update()
	if workspaceSettingsRejected(err) {
		// Some web deployments do not expose the artifact preferences.
		settings = map[string]any{webCodeSetting: false}
		body, err = update()
		if workspaceSettingsRejected(err) {
			b.workspaceStatus = "unsupported"
			return nil
		}
	}
	if err != nil {
		return err
	}
	defer body.Close()
	var c webConversation
	b.workspaceStatus = "requested"
	if json.NewDecoder(io.LimitReader(body, 256<<10)).Decode(&c) == nil && (c.UUID == "" || c.UUID == b.conversation) {
		b.workspaceStatus = c.workspaceStatus(settings)
		if b.workspaceStatus == "confirmed" && len(settings) == 1 {
			b.workspaceStatus = "code_only"
		}
	}
	return nil
}

func (r *NativeRequest) requestsHostedExecution() bool {
	for _, tool := range r.Tools {
		typ, _ := tool["type"].(string)
		if family, _ := BuiltinToolKind(typ); family == "code_execution" || dynamicBrowser(typ) && !directCallers(tool) {
			return true
		}
	}
	return false
}

// An exact client registration wins only for a client event. A first-party
// block is never translated into a local command, even on a name collision.
func (s *nativeSession) wrongWorkspace(block NativeBlock, client bool) bool {
	if !s.clientWorkspace {
		return false
	}
	switch block.Name {
	case "bash_tool", "view", "create_file", "str_replace", "present_files", "repl",
		"code_execution", "bash_code_execution", "text_editor_code_execution":
		return !client || block.Type != "tool_use" || block.Field("tool_origin") == "first_party"
	}
	return false
}
