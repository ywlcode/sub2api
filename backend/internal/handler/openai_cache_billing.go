package handler

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// Metadata is evaluated at the final usage boundary only for a real discount;
// neither a prompt hash nor client metadata is scanned to start generation.
func (h *OpenAIGatewayHandler) withCacheBillingRequestPricing(ctx context.Context, c *gin.Context, key *service.APIKey, sub *service.UserSubscription, account *service.Account, mapping service.ChannelMappingResult, model string, at time.Time, retries int, body, sessionBody []byte, compact bool) context.Context {
	return service.WithCacheBillingPricing(ctx, service.CacheBillingRequestPricing{APIKey: key, Subscription: sub, ChannelUsageFields: clientRequestedUsageFields(c, mapping, model, ""),
		PricingAt: at, HeaderTimeoutRetries: retries, RecordMetadata: func(r *service.OpenAIForwardResult) service.OpenAIRecordUsageInput {
			stampOpenAIRequestedReasoningEffort(r, c)
			session := service.ExtractClientSessionID(c)
			clientBody := body
			var hash string
			if sessionBody != nil {
				clientBody = sessionBody
				session = service.ExtractOpenAIClientSessionID(c, sessionBody)
				hash = service.HashUsageRequestPayload(body)
			}
			return service.OpenAIRecordUsageInput{InboundEndpoint: GetInboundEndpoint(c), UpstreamEndpoint: resolveOpenAIUpstreamEndpoint(c, account, r), UserAgent: c.GetHeader("User-Agent"), IPAddress: ip.GetClientIP(c),
				SessionID: session, ClientContext: service.ExtractUsageClientContext(c, clientBody), RequestPayloadHash: hash, APIKeyService: h.apiKeyService, QuotaPlatform: service.QuotaPlatform(ctx, key), NativeCompactionV2: compact}
		}})
}
