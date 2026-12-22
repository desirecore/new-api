package ratio_setting

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetExactModelRatios(t *testing.T) {
	ratios, completion := ModelRatio2JSONString(), CompletionRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, UpdateModelRatioByJSONString(ratios))
		require.NoError(t, UpdateCompletionRatioByJSONString(completion))
	})
	require.NoError(t, UpdateModelRatioByJSONString(`{"gpt-4-gizmo-*":3,"input-only":2}`))
	require.NoError(t, UpdateCompletionRatioByJSONString(`{"gpt-4-gizmo-*":0,"output-only":1}`))
	for _, name := range []string{"gpt-4-gizmo-example", "input-only", "output-only", "unknown"} {
		_, _, ok := GetExactModelRatios(name)
		require.False(t, ok, name)
	}
	input, output, ok := GetExactModelRatios("gpt-4-gizmo-*")
	require.True(t, ok)
	require.Equal(t, 3.0, input)
	require.Zero(t, output)
}
