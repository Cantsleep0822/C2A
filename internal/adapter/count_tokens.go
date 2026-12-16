package adapter

import (
	"encoding/json"
	"net/http"

	"claude2api/internal/utils"
	"github.com/gin-gonic/gin"
)

// The web backend has no official tokenizer endpoint. Make the estimate
// explicit instead of sending Claude Code to the mirror/login fallback.
func CountTokens(c *gin.Context) {
	var request anthropicRequest
	_, err := bindRequest(c, &request)
	if err != nil {
		apiBindError(c, err)
		return
	}
	if len(request.Messages) == 0 {
		apiError(c, http.StatusBadRequest, "messages must be a nonempty array")
		return
	}
	if none, err := nativeToolChoice(request.ToolChoice); err != nil {
		apiError(c, http.StatusBadRequest, err.Error())
		return
	} else if none {
		request.Tools = nil
	}
	data, _ := json.Marshal(struct {
		System   json.RawMessage    `json:"system,omitempty"`
		Messages []anthropicMessage `json:"messages"`
		Tools    json.RawMessage    `json:"tools,omitempty"`
	}{request.System, request.Messages, request.Tools})
	c.Header("X-Usage-Source", "estimated")
	c.JSON(200, gin.H{"input_tokens": utils.EstimateContentTokens(json.RawMessage(data))})
}
