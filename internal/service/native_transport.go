package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

type claudeNativeBackend struct {
	credential         [sha256.Size]byte
	proxy              string
	warmed             time.Time
	baseURL            string
	client             *ClaudeAI
	conversation       string
	deleteChat         bool
	toolSettings       map[string]any
	search             *webSearchPolicy
	sandbox            bool
	toolSearch         map[string]bool
	completionID       string
	omittedTools       []string
	webGeneration      repository.NativeWebGeneration
	instructionsSent   bool
	lastSystem         string
	toolNoteSent       bool
	extendedSearchSent bool
	workspaceStatus    string
	receiptImages      map[string]string
	promptState        *repository.NativePromptState
}

const (
	nativeInstructionsStart = "<api_instructions>\n"
	nativeInstructionsEnd   = "\n</api_instructions>\n\n"
)

func (b *claudeNativeBackend) completionPrompt(r NativeRequest, first, addToolNote bool, plan webToolPlan) string {
	if r.Continue {
		return r.Text
	}
	previous, hadSystem := b.lastSystem, b.lastSystem != ""
	if saved := b.promptState; !first && !b.instructionsSent && saved != nil {
		n := saved.SystemBytes
		hadSystem = n > 0
		if n >= 0 && n <= len(r.System) && systemDigest(r.System[:n]) == saved.SystemSHA256 {
			previous = r.System[:n]
		}
	}
	var instructions []string
	systemChanged := first || r.System != previous || r.System == "" && hadSystem
	if systemChanged {
		if r.System != "" {
			system := r.System
			if !first && hadSystem {
				remainder, samePrefix := strings.CutPrefix(system, previous)
				if update, appended := strings.CutPrefix(remainder, "\n\n"); previous != "" && samePrefix && appended {
					system = update
				} else {
					system = "These API system instructions supersede earlier ones:\n" + system
				}
			}
			instructions = append(instructions, system)
		} else if !first && hadSystem {
			instructions = append(instructions, "The earlier API system instructions no longer apply.")
		}
	}
	if addToolNote {
		note := "Use the client's tools for its workspace. The web sandbox has a separate filesystem."
		if r.ClaudeCode {
			note = "Use declared client tools for Claude Code. Web tools, UI and files are separate."
		}
		instructions = append(instructions, note)
	} else if plan.sandbox && (b.toolNoteSent || b.promptState != nil && b.promptState.ClientTools) {
		instructions = append(instructions, "The client now explicitly allows hosted code execution.")
	}
	// The website selects mode when it runs a search. Scope the reusable
	// default to direct searches and an explicit override to its own turn.
	if plan.defaultSearch {
		if systemChanged || !b.extendedSearchSent {
			instructions = append(instructions, "Use mode="+plan.searchMode+" for each direct web_search.")
		}
	} else if plan.searchMode != "" {
		instructions = append(instructions, "Use mode="+plan.searchMode+" for each web_search this turn.")
	}
	if plan.search != nil && plan.search.queryHint != "" {
		instructions = append(instructions, plan.search.queryHint)
	}
	if len(instructions) == 0 {
		return r.Text
	}
	return nativeInstructionsStart + strings.Join(instructions, "\n\n") + nativeInstructionsEnd + r.Text
}

func systemDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func (b *claudeNativeBackend) acceptedResultSystem(system string) {
	if b.instructionsSent && b.lastSystem != system {
		b.lastSystem = system
		b.extendedSearchSent = false
		b.promptState = nil
	}
}

// If the website fell back, refresh the default on the next user turn.
// Never retry the search, alter its actual input or interrupt the stream.
func (b *claudeNativeBackend) observeSearchMode(input json.RawMessage) {
	if !b.extendedSearchSent {
		return
	}
	var args struct{ Mode string }
	if json.Unmarshal(input, &args) == nil && args.Mode == "standard" {
		b.extendedSearchSent = false
		b.promptState = nil
	}
}

func (b *claudeNativeBackend) ConversationID() string { return b.conversation }

func (b *claudeNativeBackend) enableExtendedThinking(ctx context.Context) error {
	return b.client.enableExtendedThinking(ctx)
}

type nativeSavedStop struct {
	reason       string
	messageLimit json.RawMessage
	pending      bool
}

func (b *claudeNativeBackend) savedStopReason(ctx context.Context, assistantID string) nativeSavedStop {
	var snapshot struct {
		ID           string          `json:"uuid"`
		Leaf         string          `json:"current_leaf_message_uuid"`
		MessageLimit json.RawMessage `json:"message_limit"`
		Messages     []struct {
			ID         string `json:"uuid"`
			Parent     string `json:"parent_message_uuid"`
			Sender     string `json:"sender"`
			StopReason string `json:"stop_reason"`
		} `json:"chat_messages"`
	}
	if err := b.client.fetchConversation(ctx, b.baseURL, b.conversation, &snapshot); err != nil {
		var failure *NativeError
		// Do not poll on authentication failures, 429s or malformed data.
		return nativeSavedStop{pending: errors.As(err, &failure) && failure.Code == "upstream_connection_error"}
	}
	if snapshot.ID != b.conversation || assistantID == "" || snapshot.Messages == nil {
		return nativeSavedStop{}
	}
	var stop string
	found := false
	for _, message := range snapshot.Messages {
		if message.Parent == assistantID {
			return nativeSavedStop{}
		}
		if message.ID == assistantID {
			if found || message.Sender != "assistant" {
				return nativeSavedStop{}
			}
			found, stop = true, message.StopReason
		}
	}
	if !found {
		return nativeSavedStop{pending: true}
	}
	if snapshot.Leaf != "" && snapshot.Leaf != assistantID {
		return nativeSavedStop{}
	}
	return nativeSavedStop{reason: stop, messageLimit: snapshot.MessageLimit, pending: stop == ""}
}

func (b *claudeNativeBackend) omittedNativeTools() []string { return b.omittedTools }

func (b *claudeNativeBackend) retainedConversation() *repository.NativeContinuation {
	if b.deleteChat || b.conversation == "" || b.client.orgUUID == "" {
		return nil
	}
	var enabled []string
	for name, setting := range b.toolSettings {
		if setting == true {
			enabled = append(enabled, name)
		}
	}
	slices.Sort(enabled)
	if b.instructionsSent && b.promptState == nil && (b.lastSystem != "" || b.toolNoteSent || b.extendedSearchSent || b.workspaceStatus != "" || len(b.receiptImages) > 0) {
		b.promptState = &repository.NativePromptState{
			SystemBytes: len(b.lastSystem), SystemSHA256: systemDigest(b.lastSystem),
			ClientTools: b.toolNoteSent, Workspace: b.workspaceStatus, ExtendedSearch: b.extendedSearchSent,
		}
	}
	state := b.promptState
	if len(b.receiptImages) > 0 && state != nil {
		copy := *state
		copy.ReceiptImages = maps.Clone(b.receiptImages)
		state = &copy
	}
	return &repository.NativeContinuation{ConversationID: b.conversation, OrganizationID: b.client.orgUUID, EnabledSettings: enabled, PromptState: state}
}

func (b *claudeNativeBackend) Open(ctx context.Context, parent string, r NativeRequest) (io.ReadCloser, error) {
	b.completionID = ""
	b.omittedTools = nil
	previous := b.webGeneration
	b.webGeneration = repository.NativeWebGeneration{}
	tools := r.Tools
	if r.ClaudeCode {
		tools = describeClientMCPTools(tools)
	}
	plan, err := webNativeTools(tools)
	if err != nil {
		return nil, err
	}
	if r.ContainerID != "" && plan.sandbox {
		return nil, nativeError(400, "native_container_unavailable", "The hosted web sandbox cannot attach an API code execution container")
	}
	if r.Thinking.Explicit {
		if err := b.enableExtendedThinking(ctx); err != nil {
			return nil, err
		}
	}
	local := r.clientWorkspace()
	if err := b.configureWorkspace(ctx, r, local); err != nil {
		return nil, err
	}
	settings := plan.settings
	// Tool updates take effect on a new completion, including disabling a
	// previously enabled web feature when it is absent from the new tool set.
	for key, old := range b.toolSettings {
		if enabled, boolean := old.(bool); boolean && enabled {
			if _, exists := settings[key]; !exists {
				settings[key] = false
			}
		}
	}
	settingsChanged := false
	for key, setting := range settings {
		previous, known := b.toolSettings[key]
		if !known || !reflect.DeepEqual(previous, setting) {
			settingsChanged = true
			break
		}
	}
	if settingsChanged {
		body, e := b.send(ctx, "", map[string]any{"settings": settings}, false, fhttp.MethodPut)
		if e != nil {
			return nil, e
		}
		body.Close()
		if b.toolSettings == nil {
			b.toolSettings = settings
		} else {
			maps.Copy(b.toolSettings, settings)
		}
	}
	files := []string{}
	if len(r.Images) != 0 {
		b.client.requestContext = ctx
		files, err = b.client.UploadFile(r.Images)
		b.client.requestContext = nil
		if err != nil {
			return nil, err
		}
	}
	first := parent == ""
	if first {
		parent = "00000000-0000-4000-8000-000000000000"
	}
	// Temporarily hiding tools does not remove their workspace note from this branch.
	hadToolNote := !first && (b.toolNoteSent || b.promptState != nil && b.promptState.ClientTools && b.promptState.Workspace != "")
	addToolNote := !hadToolNote && !r.Continue && !r.workflowReplyOnly && local && len(r.Tools) > 0
	// Keep system instructions in conversation history. The web style can be
	// ignored by upstream defaults, so duplicating the same input there adds no
	// guarantee. Reintroduce system instructions only when their value changes.
	prompt := b.completionPrompt(r, first, addToolNote, plan)
	model, effort, toolCount := CanonicalModel(r.Model), r.Thinking.UpstreamEffort(), len(plan.tools)
	payload := map[string]any{
		"prompt": prompt, "model": model,
		"tools": plan.tools, "parent_message_uuid": parent,
		"rendering_mode": "messages", "timezone": "UTC",
		"attachments": []any{}, "files": files, "sync_sources": []any{},
	}
	if effort != "" {
		payload["effort"] = effort
	}
	body, err := b.openCompletion(ctx, payload)
	failure, rejected := err.(*NativeError)
	if rejected && failure.Status == http.StatusBadRequest && failure.upstreamLabel == "invalid_request_error" &&
		len(plan.fallbackOmissions) > 0 && ctx.Err() == nil {
		// Keep all client tools and the hosted browsing tool when the upstream
		// rejects an optional tool before generation.
		payload["tools"] = plan.fallbackTools
		body, err = b.openCompletion(ctx, payload)
		if err == nil {
			toolCount = len(plan.fallbackTools)
			b.omittedTools = plan.fallbackOmissions
		}
	}
	if failure, ok := err.(*NativeError); ok && failure.Status == 400 && failure.upstreamLabel == "invalid_request_error" {
		sent, _ := payload["tools"].([]map[string]any)
		for _, tool := range sent {
			typ, _ := tool["type"].(string)
			family, server := BuiltinToolKind(typ)
			if !server || typ == "web_search_v0" {
				continue
			}
			failure.Message += "; versioned API tool in the rejected request: " + protocolLabel(typ)
			if family == "web_search" || family == "web_fetch" {
				failure.Message += ". For direct browsing use allowed_callers=[\"direct\"]. Programmatic filtering and advanced options require upstream support"
			}
			break
		}
	}
	if err == nil && body != nil {
		if r.Continue && b.search != nil && plan.search != nil {
			plan.search.used = b.search.used
		}
		b.search = plan.search
		b.sandbox, b.toolSearch = plan.sandbox, plan.toolSearch
		if !r.Continue {
			noteSent := (hadToolNote || addToolNote) && !plan.sandbox
			if !b.instructionsSent || b.lastSystem != r.System || b.toolNoteSent != noteSent ||
				b.extendedSearchSent != plan.defaultSearch || b.promptState != nil && b.promptState.Workspace != b.workspaceStatus {
				b.promptState = nil
			}
			b.instructionsSent, b.lastSystem, b.toolNoteSent = true, r.System, noteSent
			b.extendedSearchSent = plan.defaultSearch
		}
		b.webGeneration = repository.NativeWebGeneration{
			Model: model, Effort: effort, PromptBytes: len(prompt), PrefixBytes: len(prompt) - len(r.Text), ToolCount: toolCount,
			SearchPreference: plan.searchMode, SearchDefault: plan.defaultSearch,
		}
		if r.Continue {
			// No new preference was sent on a pause_turn continuation.
			b.webGeneration.SearchPreference = previous.SearchPreference
			b.webGeneration.SearchDefault = previous.SearchDefault
		}
		if local {
			b.webGeneration.Workspace = b.workspaceStatus
		}
		settings := b.webGeneration
		r.Observe.record(NativeObservation{WebGeneration: &settings})
	}
	return body, err
}

func (b *claudeNativeBackend) openCompletion(ctx context.Context, payload map[string]any) (io.ReadCloser, error) {
	// Match the web client's completion/stop correlation. A delayed cleanup
	// must never stop a newer generation opened manually in the mirror.
	b.completionID = uuid.NewString()
	payload["completion_request_id"] = b.completionID
	body, err := b.post(ctx, "completion", payload, true)
	if failure, ok := err.(*NativeError); ok && failure.Code != "upstream_connection_error" && failure.Code != "native_protocol_error" {
		b.completionID = "" // An explicit HTTP rejection did not open a generation.
	}
	return body, err
}

func (b *claudeNativeBackend) Submit(ctx context.Context, result NativeResult) error {
	result.Type = "tool_result"
	result.Content = webNativeResultContent(result.Content)
	body, err := b.post(ctx, "tool_result", result, false)
	if err == nil {
		body.Close()
	}
	return err
}

// Claude.ai's image result requires file_name in addition to the API source.
// Copy only the wire envelope so receipt evidence keeps the caller's bytes.
func webNativeResultContent(content any) any {
	var blocks []any
	switch value := content.(type) {
	case string:
		return []map[string]any{{"type": "text", "text": value}}
	case []any:
		blocks = slices.Clone(value)
	case []map[string]any:
		blocks = make([]any, len(value))
		for i, block := range value {
			blocks[i] = block
		}
	default:
		return content
	}
	for i, item := range blocks {
		block, ok := item.(map[string]any)
		if !ok || block["type"] != "image" {
			continue
		}
		if name, ok := block["file_name"].(string); ok && name != "" {
			continue
		}
		name := fmt.Sprintf("tool-result-image-%d", i+1)
		source, _ := block["source"].(map[string]any)
		switch source["media_type"] {
		case "image/png":
			name += ".png"
		case "image/jpeg":
			name += ".jpg"
		case "image/gif":
			name += ".gif"
		case "image/webp":
			name += ".webp"
		}
		copy := maps.Clone(block)
		copy["file_name"] = name
		blocks[i] = copy
	}
	return blocks
}

func (b *claudeNativeBackend) post(ctx context.Context, action string, payload any, stream bool) (io.ReadCloser, error) {
	return b.send(ctx, action, payload, stream, fhttp.MethodPost)
}

func (b *claudeNativeBackend) send(ctx context.Context, action string, payload any, stream bool, method string) (io.ReadCloser, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	base := b.baseURL
	if base == "" {
		base = claudeAIBaseURL
	}
	target := fmt.Sprintf("%s/api/organizations/%s/chat_conversations/%s", base, b.client.orgUUID, b.conversation)
	if action != "" {
		target += "/" + action
	}
	req, err := b.client.request(method, target, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("referer", claudeAIBaseURL+"/chat/"+b.conversation)
	if stream {
		req.Header.Set("accept", "text/event-stream")
	}
	resp, err := doUpstream(b.client.client, req)
	if err != nil {
		return nil, nativeError(502, "upstream_connection_error", "Claude.ai connection failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		// Do not return cookies, upstream identifiers or arbitrary error bodies.
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		return nil, upstreamHTTPRejection(resp.StatusCode, action, data, resp.Header)
	}
	if stream {
		if header := resp.Header.Get("Content-Type"); header != "" {
			mediaType, _, parseErr := mime.ParseMediaType(header)
			if parseErr != nil || mediaType != "text/event-stream" {
				resp.Body.Close()
				return nil, nativeProtocolError("completion returned a non-SSE response; check upstream authentication or proxy routing")
			}
		}
	}
	return resp.Body, nil
}

func (b *claudeNativeBackend) Close() {
	if b.deleteChat {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		body, err := b.send(ctx, "", map[string]any{"uuid": b.conversation}, false, fhttp.MethodDelete)
		if err == nil {
			body.Close()
		} else {
			slog.Warn("[native] configured conversation deletion could not be confirmed")
		}
	}
	b.client.client.CloseIdleConnections()
}

// Stop only the completion that this backend opened, even if its opening HTTP
// request was cancelled before response headers arrived. Never stop by join.
func (b *claudeNativeBackend) Abort(ctx context.Context) error {
	if b.completionID == "" {
		return nil
	}
	body, err := b.post(ctx, "stop_response", map[string]any{"completion_request_id": b.completionID}, false)
	if err == nil {
		body.Close()
		b.completionID = "" // This generation's scoped stop was already acknowledged.
	}
	return err
}

// Each conversation owns its own parent, settings, deadlines and completion ID.
// Only reuse the HTTP transport and cookie jar of a recently completed session
// with the same API owner, account, organization, credential and proxy.
func (b *claudeNativeBackend) matchesAccount(a *repository.Account) bool {
	return (a.OrgUUID == "" || a.OrgUUID == b.client.orgUUID) && b.credential == sha256.Sum256([]byte(SessionKey(a)))
}

func (m *NativeManager) warmedClient(account *repository.Account, owner, proxy string) (*ClaudeAI, time.Time) {
	if owner == "" || account.OrgUUID == "" {
		return nil, time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.owner != owner || s.account != account.Email || !s.mu.TryLock() {
			continue
		}
		b, ok := s.backend.(*claudeNativeBackend)
		if ok && s.reclaimable() && s.parentKnown && time.Since(b.warmed) < 2*time.Minute && b.proxy == proxy && b.matchesAccount(account) {
			client := &ClaudeAI{client: b.client.client, headers: b.client.headers, orgUUID: account.OrgUUID}
			warmed := b.warmed
			s.mu.Unlock()
			return client, warmed
		}
		s.mu.Unlock()
	}
	return nil, time.Time{}
}

func (m *NativeManager) newNativeBackend(ctx context.Context, account *repository.Account, r NativeRequest) (NativeBackend, error) {
	cfg := config.Get()
	client, warmed := m.warmedClient(account, r.Owner, cfg.Proxy)
	return connectNativeBackend(ctx, account, r, nil, cfg, client, warmed)
}

func resumeNativeBackend(ctx context.Context, state *repository.NativeContinuation) (NativeBackend, error) {
	account, accountErr := AccountByEmailContext(ctx, state.Account)
	if accountErr != nil {
		return nil, &NativeError{Status: 503, Code: "native_database_unavailable", Message: "Cannot read the selected account from the database", RetryAfter: 5}
	}
	if account == nil {
		return nil, nativeError(409, "account_unavailable", "Selected account is no longer available")
	}
	return connectNativeBackend(ctx, account, NativeRequest{Model: state.Model}, state, config.Get(), nil, time.Time{})
}

func connectNativeBackend(ctx context.Context, account *repository.Account, r NativeRequest, saved *repository.NativeContinuation, cfg config.Settings, client *ClaudeAI, warmed time.Time) (NativeBackend, error) {
	if saved != nil && ((cfg.ChatDelete && !saved.ProtectedAfterQuota) || (account.OrgUUID != "" && account.OrgUUID != saved.OrganizationID)) {
		return nil, nativeError(409, "native_session_lost", "The original account or retained conversation is no longer available")
	}
	// NativeManager owns per-turn deadlines and cancellation. A client-wide
	// timeout would include every local tool execution across the whole stream.
	if client == nil {
		client = newClaudeAI(SessionKey(account), cfg.Proxy, account.Email, 0, account.OrgUUID)
	}
	setupCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	client.requestContext = setupCtx
	initialized := false
	defer func() {
		client.requestContext = nil
		cancel()
		if !initialized {
			client.client.CloseIdleConnections()
		}
	}()
	if warmed.IsZero() {
		if err := client.WarmUp(); err != nil {
			return nil, nativeSetupError(err, "session initialization")
		}
		warmed = time.Now()
	}
	if client.orgUUID == "" {
		observed, err := client.lookupAccount(setupCtx)
		if err != nil {
			return nil, nativeSetupError(err, "organization lookup")
		}
		info := observed.UserInfo()
		if info.OrgUUID == "" || !strings.EqualFold(account.Email, info.Email) {
			return nil, &NativeError{Status: http.StatusForbidden, Code: "native_account_binding_unverified",
				Message: "The selected account's identity and organization could not be verified", NoRetry: true}
		}
		client.orgUUID = info.OrgUUID
	}
	backend := &claudeNativeBackend{client: client, deleteChat: cfg.ChatDelete, warmed: warmed, proxy: cfg.Proxy, credential: sha256.Sum256([]byte(SessionKey(account)))}
	if saved != nil {
		if saved.ProtectedAfterQuota {
			backend.deleteChat = false
		}
		if _, err := uuid.Parse(saved.ConversationID); err != nil || client.orgUUID != saved.OrganizationID {
			return nil, nativeError(409, "native_session_lost", "The original account or retained conversation is no longer available")
		}
		backend.conversation = saved.ConversationID
		backend.promptState = saved.PromptState
		if saved.PromptState != nil {
			backend.receiptImages = maps.Clone(saved.PromptState.ReceiptImages)
			backend.workspaceStatus = saved.PromptState.Workspace
			backend.extendedSearchSent = saved.PromptState.ExtendedSearch
		}
		backend.toolSettings = make(map[string]any, len(saved.EnabledSettings))
		for _, name := range saved.EnabledSettings {
			backend.toolSettings[name] = true
		}
	} else {
		var settings map[string]any
		if r.clientWorkspace() {
			settings = workspaceSettings(r)
		}
		conv, err := client.createConversation(CanonicalModel(r.Model), r.Thinking.Explicit, settings)
		if err != nil {
			var failure *NativeError
			if errors.As(err, &failure) && failure.setupDenial != "" {
				failure.setupAccountRevision = account.UpdatedAt
				probeCtx, stopProbe := context.WithTimeout(setupCtx, 2*time.Second)
				observed, checkErr := client.lookupAccount(probeCtx)
				stopProbe()
				failure.setupAccountCheck = nativeSetupAccountCheck(*account, client.orgUUID, observed, checkErr)
				if status := accountStatusFromCheck(failure.setupAccountCheck); status != "" {
					saveCtx, stopSave := context.WithTimeout(setupCtx, time.Second)
					repository.SaveAccountValidation(saveCtx, *account, repository.Account{Status: status, StatusReason: failure.setupAccountCheck}, false)
					stopSave()
				}
			}
			return nil, nativeSetupError(err, "conversation creation")
		}
		backend.conversation = conv.UUID
		if settings != nil && conv.workspaceStatus(settings) == "confirmed" {
			backend.workspaceStatus = "confirmed"
		}
		// Some accounts already have browsing enabled at creation. Only
		// reuse an explicit true on a requested browser, never infer it.
		if len(conv.Settings) != 0 && len(r.Tools) != 0 && !r.NoTools {
			for _, tool := range r.Tools {
				if tool["name"] != "web_search" && tool["name"] != "web_fetch" {
					continue
				}
				typ, _ := tool["type"].(string)
				if directWebSearch(typ, tool) || directWebFetch(typ, tool) {
					var current struct {
						Search bool `json:"enabled_web_search"`
					}
					if json.Unmarshal(conv.Settings, &current) == nil && current.Search {
						backend.toolSettings = map[string]any{"enabled_web_search": true}
					}
					break
				}
			}
		}
	}
	initialized = true
	return backend, nil
}

// Compare a read-only response from the same credential and organization.
// Membership confirms the account context, never permission for a write.
func nativeSetupAccountCheck(account repository.Account, organization string, observed *ClaudeAccount, err error) string {
	if IsRejectedAccountSession(err) {
		return "account_check_session_rejected"
	}
	var failure *NativeError
	if errors.As(err, &failure) && failure.Status == http.StatusForbidden {
		return "account_check_forbidden"
	}
	if err != nil || observed == nil || observed.EmailAddress == "" {
		return "account_check_unconfirmed"
	}
	if !strings.EqualFold(account.Email, observed.EmailAddress) {
		return "account_check_identity_mismatch"
	}
	if organization == "" || observed.Memberships == nil {
		return "account_check_organization_unconfirmed"
	}
	complete := true
	for _, membership := range observed.Memberships {
		if membership.Organization.UUID == organization {
			return "account_check_organization_matched"
		}
		complete = complete && membership.Organization.UUID != ""
	}
	if !complete {
		return "account_check_organization_unconfirmed"
	}
	return "account_check_organization_missing"
}
