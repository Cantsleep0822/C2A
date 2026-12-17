package adapter

import (
	"encoding/json"
	"net/http"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

var replayNativePendingTurn = func(owner string, turn service.NativeTurn, firstDelivery bool, deliver func() bool) bool {
	return service.DefaultNativeManager().ReplayPendingTurn(owner, turn, firstDelivery, deliver)
}

func serveNativeReplay(c *gin.Context, raw json.RawMessage, endpoint, model string, stream, includeUsage bool, key nativeRequestKey, prior nativeRequestEntry, started time.Time) bool {
	if len(prior.replay) == 0 || c.Request.Context().Err() != nil || (prior.fallbackDelivery && stream) {
		return false
	}
	var out service.NativeTurn
	if json.Unmarshal(prior.replay, &out) != nil {
		return false
	}
	// No request parsing/submission path runs here. This only redelivers the
	// identical response, with the original tool IDs, under the session lock.
	var deliveryErr error
	var usage repository.TextUsage
	timing := nativeStreamTiming{started: started, trace: &nativeCallTrace{started: started}}
	replayed := replayNativePendingTurn(nativeOwner(c), out, prior.fallbackDelivery, func() bool {
		if c.Request.Context().Err() != nil ||
			(prior.fallbackDelivery && !nativeRequests.claimFallback(key, prior.requestID)) {
			return false
		}
		c.Set("native_response_replayed", true)
		c.Header("X-Native-Response-Replayed", "true")
		c.Header("X-Tool-Protocol", "native-web")
		c.Header("X-Usage-Source", "estimated")
		nativeToolHeaders(c, out.OmittedTools, out.WebSearchLimits)
		usage = nativeUsage(service.NativeRequest{}, out, nil)
		if prior.fallbackDelivery {
			usage = prior.replayUsage
		}
		if stream {
			wire := newNativeOutput(c, endpoint, model, out.ResponseID, out.PreviousResponseID, out.Metadata)
			wire.timing = &timing
			for i, block := range out.Blocks {
				wire.event(service.NativeEvent{Type: "start", Index: i, Block: block})
				wire.event(service.NativeEvent{Type: "stop", Index: i, Block: block})
			}
			wire.finish(out, usage, includeUsage)
			timing.delivery = wire.sseWriter.delivery(started)
			if wire.sseWriter.err != nil {
				deliveryErr = cancelledNativeStream()
			}
		} else {
			controller := http.NewResponseController(c.Writer)
			if controller.SetWriteDeadline(time.Now().Add(nativeStreamWriteTimeout)) == nil {
				defer controller.SetWriteDeadline(time.Time{})
			}
			c.JSON(200, nativeObject(endpoint, model, out, usage, time.Now().Unix()))
			if len(c.Errors) > 0 {
				deliveryErr = cancelledNativeStream()
			}
		}
		return true
	})
	if replayed {
		if c.Request.Context().Err() != nil {
			deliveryErr = cancelledNativeStream()
		}
		stage := "pending_read_response_replayed"
		if prior.fallbackDelivery {
			stage = "pending_tool_response_delivered"
			if deliveryErr != nil {
				cancelUndeliveredJSONTool(nativeOwner(c), out)
				stage = "pending_tool_delivery_failed"
			}
		}
		timing.trace.observe(service.NativeObservation{Stage: stage})
		c.Set("api_logged", true)
		logNative(c, raw, endpoint, model, stream, service.NativeRequest{}, out, deliveryErr, timing, usage)
	}
	return replayed
}
