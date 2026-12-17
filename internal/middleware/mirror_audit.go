package middleware

import (
	"claude2api/internal/repository"
	"context"
	"net/http"
)

// This travels in request context, never a client-supplied or public header.
type MirrorAudit struct {
	LimitDiagnostics *repository.NativeLogDiagnostics `json:"-"`
	Account          string                           `json:"-"`
	OrganizationID   string                           `json:"-"`
	ClientCanceled   bool                             `json:"-"`
	ConversationID   string                           `json:"conversation_id,omitempty"`
	Model            string                           `json:"-"`
	UpstreamHost     string                           `json:"upstream_host,omitempty"`
	UpstreamStatus   int                              `json:"upstream_status,omitempty"`
	UpstreamError    string                           `json:"upstream_error,omitempty"`
	RequestShape     map[string]string                `json:"request_shape,omitempty"`
	Validation       []string                         `json:"validation_issues,omitempty"`
	BlockedUntil     string                           `json:"blocked_until,omitempty"`
}

type mirrorAuditKey struct{}

func WithMirrorAudit(r *http.Request, audit *MirrorAudit) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), mirrorAuditKey{}, audit))
}

func MirrorAuditFrom(r *http.Request) *MirrorAudit {
	audit, _ := r.Context().Value(mirrorAuditKey{}).(*MirrorAudit)
	return audit
}
