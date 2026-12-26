package middleware

import (
	"net/http"
	"os"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

// An HTTP submission may enter both plugin preselection and Distribute. Only
// reuse an allow decision within this HTTP request, never between WS frames.
func admitVideoSubmission(c *gin.Context, name string) bool {
	// Native plugins can declare other submit methods. Their decoders set
	// resolved_task_model only for submissions, never for query intents.
	if common.GetContextKeyBool(c, constant.ContextKeyVideoPolicy) || (c.Request.Method != http.MethodPost && c.GetString("resolved_task_model") == "") {
		return true
	}
	if denied := VideoModelAccessError(c, name); denied != nil {
		// A native plugin's generic error renderer would discard this code.
		c.AbortWithStatusJSON(denied.StatusCode, gin.H{"error": denied.ToOpenAIError()})
		return false
	}
	return true
}

// VideoModelAccessError also checks each Responses WebSocket create, including
// requests using an already selected channel.
func VideoModelAccessError(c *gin.Context, name string) *types.NewAPIError {
	if (os.Getenv("DESIRECORE_VIDEO_POLICY_URL") == "" && os.Getenv("DESIRECORE_VIDEO_POLICY_TOKEN") == "") || !isVideoSubmission(c, name) {
		return nil
	}
	if denied := service.CheckVideoAccess(c.Request.Context(), c.GetInt("id"), i18n.StatedLang(c)); denied != nil {
		return denied
	}
	common.SetContextKey(c, constant.ContextKeyVideoPolicy, true)
	return nil
}

// Do not use RelayModeVideoSubmit to classify plugins: image and music
// submissions also use it. Native query intents terminate before Distribute.
func isVideoSubmission(c *gin.Context, name string) bool {
	path := c.Request.URL.Path
	if path == "/v1/videos" || path == "/v1/video/generations" ||
		strings.HasPrefix(path, "/v1/videos/") && strings.HasSuffix(path, "/remix") ||
		c.GetInt("relay_mode") == relayconstant.RelayModeMidjourneyVideo || name == "mj_video" {
		return true
	}
	if name == "" {
		return false
	}
	generation := jsplugin.DefaultRegistry.Generation()
	if pinned, ok := common.GetContextKeyType[jsplugin.PinnedPlugin](c, jsplugin.ContextKeyPinnedPlugin); ok && pinned.Generation != nil {
		generation = pinned.Generation
	}
	normalized := ratio_setting.RoutingMatchModelName(name)
	for item := range strings.SplitSeq(os.Getenv("DESIRECORE_VIDEO_MODELS"), ",") {
		if item = strings.TrimSpace(item); item != "" && (strings.EqualFold(item, name) || strings.EqualFold(item, normalized)) {
			return true
		}
	}
	if _, ok := lookupTaskPluginEndpoint(generation, http.MethodPost, "/v1/videos", name); ok {
		return true
	}
	if normalized != name {
		_, ok := lookupTaskPluginEndpoint(generation, http.MethodPost, "/v1/videos", normalized)
		return ok
	}
	return false
}
