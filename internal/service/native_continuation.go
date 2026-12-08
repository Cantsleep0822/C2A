package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

func (m *NativeManager) restoreCompleted(ctx context.Context, r NativeRequest) (*nativeSession, error) {
	if m.resumeBackend == nil || (config.Get().ChatDelete && !m.forkPolicy.enabled) || r.Continue || r.CloseAfterTurn ||
		len(r.Results) != 0 || (r.ResumeID == "" && r.HistoryID == "") {
		return nil, nil
	}
	saved, err := repository.LoadNativeContinuation(ctx, r.Owner, r.ResumeID, r.HistoryID)
	if err != nil {
		return nil, nativeContinuationDatabaseError()
	}
	if saved == nil {
		return nil, nil
	}
	if config.Get().ChatDelete && !saved.ProtectedAfterQuota {
		return nil, nil
	}
	if r.Model != saved.Model {
		return nil, nativeError(409, "native_session_mismatch", "Cannot change model inside a native session")
	}
	m.reclaimIdleCapacity()
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.stop:
		return nil, nativeError(503, "native_manager_closed", "Service is shutting down")
	default:
	}
	if s := m.sessions[saved.SessionID]; s != nil {
		return s, nil // A concurrent request restored it after the initial lookup.
	}
	if len(m.sessions) >= m.maxSessions {
		return nil, &NativeError{Status: 429, Code: "native_capacity", Message: "Native session capacity reached; retry after existing sessions finish", RetryAfter: 2}
	}
	s := &nativeSession{
		id: saved.SessionID, owner: saved.Owner, account: saved.Account, model: saved.Model, parent: saved.ParentID,
		lastClientCall: saved.ClientCallID, lastServerCall: saved.ServerCallID,
		pending: map[string]bool{}, serverCalls: map[string]string{}, completed: saved, restored: true, parentKnown: true, last: time.Now(),
	}
	if len(saved.RecoveryReadIDs) > 0 && len(saved.RecoveryReadIDs) <= 128 {
		s.recoveryReadIDs = make(map[string]struct{}, len(saved.RecoveryReadIDs))
		for _, id := range saved.RecoveryReadIDs {
			s.recoveryReadIDs[id] = struct{}{}
		}
	}
	if saved.ContainerID != "" {
		container, _ := json.Marshal(map[string]string{"id": saved.ContainerID})
		s.metadata = map[string]json.RawMessage{"container": container}
	}
	for _, id := range []string{saved.ClientCallID, saved.ServerCallID} {
		if id == "" {
			continue
		}
		if _, exists := m.calls[s.owner+"\x00"+id]; exists {
			return nil, nativeError(409, "native_session_mismatch", "Saved tool history conflicts with an active native session")
		}
		s.callIDs = append(s.callIDs, id)
	}
	for _, id := range s.callIDs {
		m.calls[s.owner+"\x00"+id] = s.id
	}
	m.sessions[s.id] = s
	return s, nil
}

func (m *NativeManager) saveCompleted(ctx context.Context, s *nativeSession) {
	backend, ok := s.backend.(interface {
		retainedConversation() (string, string, []string)
	})
	if m.resumeBackend == nil || !ok || (config.Get().ChatDelete && !s.forkHeld) || !s.parentKnown {
		return
	}
	conversation, org, settings := backend.retainedConversation()
	if conversation == "" || org == "" {
		return
	}
	tools := s.tools
	if s.nextTools != nil {
		tools = s.nextTools.tools
	}
	var container struct{ ID string }
	_ = json.Unmarshal(s.metadata["container"], &container)
	s.completed = &repository.NativeContinuation{
		SessionID: s.id, Owner: s.owner, Account: s.account, Model: s.model,
		ConversationID: conversation, OrganizationID: org, ParentID: s.parent,
		ClientCallID: s.lastClientCall, ServerCallID: s.lastServerCall,
		HasTools: len(tools) > 0, HasSystem: s.system != "", EnabledSettings: settings, ContainerID: container.ID,
		ProtectedAfterQuota: s.forkHeld,
	}
	for id := range s.recoveryReadIDs {
		s.completed.RecoveryReadIDs = append(s.completed.RecoveryReadIDs, id)
	}
	slices.Sort(s.completed.RecoveryReadIDs)
	if err := repository.SaveNativeContinuation(context.WithoutCancel(ctx), s.completed); err != nil {
		slog.Warn("[native] completed continuation could not be saved", "session", s.id)
	}
}

func (m *NativeManager) claimCompleted(ctx context.Context, s *nativeSession) error {
	if s.completed == nil {
		return nil
	}
	claimed, err := repository.RemoveNativeContinuation(ctx, s.owner, s.id, s.completed.ParentID)
	if err != nil {
		return nativeContinuationDatabaseError()
	}
	if !claimed {
		m.drop(s) // The saved parent was consumed or revoked by another worker.
		return nativeError(409, "native_session_mismatch", "The saved turn advanced or was revoked; continue with the latest conversation history")
	}
	s.completed = nil
	return nil
}

func nativeContinuationDatabaseError() error {
	return &NativeError{Status: 503, Code: "native_continuation_database_unavailable", Message: "Cannot access saved native conversation state; retry after the database is available", RetryAfter: 5}
}
