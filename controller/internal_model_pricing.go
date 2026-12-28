package controller

import (
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
)

// InternalModelPricing is a separate service credential boundary. Deploy only
// behind an internal TLS endpoint. Never interpret a dashboard token or session
// as authority to publish prices, or forward a service token to dashboard auth.
func InternalModelPricing(c *gin.Context) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodPatch {
		c.AbortWithStatus(http.StatusMethodNotAllowed)
		return
	}
	// Only the co-located TLS proxy can publish prices. Forwarding
	// headers describe the original caller, never the transport peer.
	host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	allowed := pricingPublisherScope(c)
	if len(allowed) == 0 {
		return
	}

	defer func() {
		if c.Writer.Status() == http.StatusForbidden {
			logger.LogWarn(c, "Model pricing service denied an out-of-scope request from %s", c.ClientIP())
		}
	}()
	names := c.QueryArray("model")
	var request struct {
		Changes []model.ModelPricingChange `json:"changes"`
	}
	if c.Request.Method == http.MethodPatch {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
		if c.ContentType() != "application/json" || common.DecodeJsonBody(c.Request.Body, &request) != nil || len(request.Changes) == 0 {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		names = make([]string, 0, len(request.Changes))
		for _, change := range request.Changes {
			names = append(names, change.ModelName)
		}
	} else if len(names) == 0 {
		for name := range allowed {
			names = append(names, name)
		}
	}
	if len(names) > len(allowed) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	for _, name := range names {
		if !allowed[name] {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
	}

	// GetModelPricingSnapshot sorts its input. Keep the submitted change order.
	snapshot, err := model.GetModelPricingSnapshot(slices.Clone(names))
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	const mode = "billing_setting.billing_mode"
	const expression = "billing_setting.billing_expr"
	entries := make([]gin.H, 0, len(names))
	drafts := make(map[string]model.PricingValues, len(names))
	for _, entry := range snapshot.Entries {
		current, _ := entry.Configured[expression].(string)
		// A provider variant can shadow the model-level expression. Keep
		// such models under explicit operator review, including stale overrides.
		if len(entry.PluginVariants) > 0 || entry.Configured[mode] != billing_setting.BillingModeTieredExpr || strings.TrimSpace(current) == "" {
			continue
		}
		drafts[entry.ModelName] = entry.Configured
		if c.Request.Method == http.MethodPatch {
			continue
		}
		entries = append(entries, gin.H{
			"model_name": entry.ModelName, "version": entry.Version,
			"configured": model.PricingValues{mode: billing_setting.BillingModeTieredExpr, expression: current},
		})
	}
	if c.Request.Method == http.MethodGet {
		common.ApiSuccess(c, gin.H{"entries": entries})
		return
	}

	for i, change := range request.Changes {
		draft, ok := drafts[change.ModelName]
		if !ok || change.Reset {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		for key, value := range change.Pricing {
			if key != expression && (key != mode || value != billing_setting.BillingModeTieredExpr) {
				c.AbortWithStatus(http.StatusForbidden)
				return
			}
		}
		next, _ := change.Pricing[expression].(string)
		if strings.TrimSpace(next) == "" || change.ExpectedVersion == "" {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		// Compare the full, unredacted version in the existing locked batch
		// update. The service supplies only the replacement expression.
		draft[expression] = next
		request.Changes[i].Pricing = draft
	}
	if err := model.UpdateModelPricing(request.Changes); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, model.ErrModelPricingConflict) {
			status = http.StatusConflict
		}
		logger.LogWarn(c, "Model pricing service update rejected with status %d from %s", status, c.ClientIP())
		c.AbortWithStatus(status)
		return
	}
	logger.LogInfo(c, common.LogText("Model pricing service updated models %q from %s", names, c.ClientIP()))
	common.ApiSuccess(c, gin.H{"updated_models": names})
}

// pricingPublisherScope fails closed on a missing or malformed scope, including
// an empty list: a snapshot with no names would otherwise select every model.
func pricingPublisherScope(c *gin.Context) map[string]bool {
	secret := os.Getenv("DESIRECORE_MODEL_PRICING_TOKEN")
	expiry, err := time.Parse(time.RFC3339, os.Getenv("DESIRECORE_MODEL_PRICING_EXPIRES_AT"))
	scope := strings.TrimSpace(os.Getenv("DESIRECORE_MODEL_PRICING_MODELS"))
	if err != nil || !time.Now().Before(expiry) || len(secret) < 32 ||
		strings.ContainsAny(secret, " \r\n\t") || scope == "" || strings.Contains(scope, "*") {
		c.AbortWithStatus(http.StatusNotFound)
		return nil
	}
	headers := c.Request.Header.Values("Authorization")
	if len(headers) != 1 || subtle.ConstantTimeCompare([]byte(headers[0]), []byte("Bearer "+secret)) != 1 {
		logger.LogWarn(c, "Model pricing service authentication failed from %s", c.ClientIP())
		c.AbortWithStatus(http.StatusUnauthorized)
		return nil
	}
	allowed := make(map[string]bool)
	for name := range strings.SplitSeq(scope, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			c.AbortWithStatus(http.StatusNotFound)
			return nil
		}
		allowed[name] = true
	}
	return allowed
}
