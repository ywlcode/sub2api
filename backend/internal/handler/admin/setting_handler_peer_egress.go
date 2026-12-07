package admin

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/gin-gonic/gin"
)

func (h *SettingHandler) ListPeerEgress(c *gin.Context) {
	out, err := h.settingService.ListPeerEgress(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, out)
}
func (h *SettingHandler) UpdatePeerEgress(c *gin.Context) {
	var req struct {
		Processing     *string                     `json:"processing_proxy_url"`
		Forward        *string                     `json:"forward_proxy_url"`
		ForwardProxies *[]site.ForwardProxySetting `json:"forward_proxies"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Processing == nil || req.Forward == nil && req.ForwardProxies == nil {
		response.BadRequest(c, "Processing proxy and either a forwarding proxy URL or forwarding proxy list are required; use empty values for the node default.")
		return
	}
	settings := site.EgressSettings{Processing: *req.Processing}
	if req.Forward != nil {
		settings.Forward = *req.Forward
	}
	if req.ForwardProxies != nil {
		settings.ForwardProxies = *req.ForwardProxies
	}
	canonical, err := settings.Canonical()
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	settings = canonical
	if err := h.settingService.SetPeerEgress(c.Request.Context(), c.Param("node"), settings); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, settings)
}
