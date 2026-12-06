package adapter

import "github.com/gin-gonic/gin"

// Provider balance probes are API requests, not cookie-authenticated mirror
// traffic. Web account windows cannot be represented as a purchased API balance.
func UnsupportedBillingUsage(c *gin.Context) {
	c.Set("billing_usage_probe", true)
	c.Header("Cache-Control", "no-store")
	c.Header("x-should-retry", "false")
	c.JSON(501, gin.H{
		"type": "error", "request_id": c.GetString("request_id"),
		"error": gin.H{"type": "not_supported_error", "code": "billing_usage_unavailable", "retryable": false, "message": "This gateway has no purchased API balance. View estimated token usage and account quota windows in the dashboard; disable automatic balance probes for this provider."},
	})
}
