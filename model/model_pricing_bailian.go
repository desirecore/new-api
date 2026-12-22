package model

import (
	"errors"
	"math"
	"regexp"
	"strconv"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/bailianstream"
)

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
