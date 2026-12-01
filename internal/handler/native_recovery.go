package handler

import (
	"claude2api/internal/repository"
	"encoding/json"
	"github.com/gin-gonic/gin"
)

// Admin only: may contain real tool output and instructions. No mutation or
// upstream request is triggered by inspecting recovery evidence.
func AdminNativeRecovery(c *gin.Context) {
	state, err := repository.LoadNativeRecovery(c.Request.Context(), c.Param("session"))
	if err != nil {
		c.JSON(503, gin.H{"error": "Recovery database unavailable"})
		return
	}
	if state == nil {
		c.JSON(404, gin.H{"error": "Recovery record not found or expired"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"session_id": state.SessionID, "account": state.Account, "conversation_id": state.ConversationID, "parent_id": state.ParentID, "model": state.Model, "reason": state.Reason, "expires_at": state.ExpiresAt, "evidence": json.RawMessage(state.Payload)})
}
