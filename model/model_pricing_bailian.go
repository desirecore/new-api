package model

import (
	"errors"
	"math"
	"regexp"
	"strconv"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/bailianstream"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

func IsBailianASRModel(name string) bool {
	return name == bailianstream.ModelFun || name == bailianstream.ModelQwen
}

// BailianASRRates holds either a per-second expression or two explicit token
// ratios. Never fill missing prices from self-use or completion defaults.
type BailianASRRates struct {
	SecondsExpr     string
	ModelRatio      float64
	CompletionRatio float64
}

func validASRTokenRates(mode string, input, output float64) bool {
	return mode == billing_setting.BillingModeRatio &&
		input > 0 && !math.IsInf(input, 1) && output > 0 && !math.IsInf(output, 1)
}

// GetBailianASRRates is shared by the public catalog, model list and relay.
func GetBailianASRRates(name string) (BailianASRRates, bool) {
	if _, perCall := ratio_setting.GetModelPrice(name, false); perCall {
		return BailianASRRates{}, false
	}
	mode := billing_setting.GetBillingMode(name)
	switch name {
	case bailianstream.ModelFun:
		expr, ok := billing_setting.GetBillingExpr(name)
		if !ok || mode != billing_setting.BillingModeTieredExpr || ratio_setting.HasConfiguredModelRatio(name) {
			return BailianASRRates{}, false
		}
		_, err := BailianASRSecondsPrice(name, expr)
		return BailianASRRates{SecondsExpr: expr}, err == nil
	case bailianstream.ModelQwen:
		input, output, ok := ratio_setting.GetExactModelRatios(name)
		return BailianASRRates{ModelRatio: input, CompletionRatio: output}, ok && validASRTokenRates(mode, input, output)
	}
	return BailianASRRates{}, false
}

// Only the flat rate emitted by the visual task price editor is valid for
// streaming Fun-ASR. The channel reports cumulative seconds and the public
// catalog promises a single unit price for the entire recording.
var bailianSecondsRate = regexp.MustCompile(`^\s*tier\s*\(\s*"base"\s*,\s*u\s*\(\s*"seconds"\s*\)\s*\*\s*((?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?)\s*\)\s*$`)

// BailianASRSecondsPrice checks the same contract at save, listing and relay
// time. Quota calculation always uses the frozen task expression.
func BailianASRSecondsPrice(name, expression string) (float64, error) {
	_, body := billingexpr.ParseExprVersion(expression)
	match := bailianSecondsRate.FindStringSubmatch(body)
	if name != bailianstream.ModelFun || match == nil {
		return 0, errors.New(`expected a single Fun-ASR rate: tier("base", u("seconds") * price)`)
	}
	rate, err := strconv.ParseFloat(match[1], 64)
	if err != nil || rate <= 0 || math.IsInf(rate, 0) {
		return 0, errors.New("Fun-ASR requires a finite positive price per second")
	}
	return rate, nil
}

func bailianASRUsageSchema() map[string]jsplugin.UsageFieldSchema {
	return map[string]jsplugin.UsageFieldSchema{
		"seconds": {
			Type: "number", Unit: "second",
			Description: jsplugin.LocalizedText{"en": "Speech recognition unit price", "zh": "语音识别单价"},
		},
	}
}
