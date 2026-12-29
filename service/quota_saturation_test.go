package service

import (
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestAttachQuotaSaturationNestsUnderAdminInfo verifies the saturation marker
// is nested under other.admin_info.quota_saturation so it is admin-only (the
// log formatter strips admin_info for non-admin viewers).
func TestAttachQuotaSaturationNestsUnderAdminInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(nil)

	relayInfo := &relaycommon.RelayInfo{
		UserId:          7,
		OriginModelName: "gpt-image-1",
		QuotaClamp: &common.QuotaClamp{
			Op:       "QuotaFromDecimal",
			Kind:     common.QuotaClampOverflow,
			Original: 1.8e19,
			Clamped:  common.MaxQuota,
		},
	}

	other := model.NewLogOther()
	other.SetPublic("model_price", 0.004)
	attachQuotaSaturation(ctx, relayInfo, other)

	adminInfo, ok := other.Snapshot()["admin_info"].(map[string]any)
	require.True(t, ok, "admin_info should be created")
	sat, ok := adminInfo["quota_saturation"].(map[string]any)
	require.True(t, ok, "quota_saturation should be nested under admin_info")
	require.Equal(t, "QuotaFromDecimal", sat["op"])
	require.Equal(t, common.QuotaClampOverflow, sat["kind"])
	require.Equal(t, common.MaxQuota, sat["clamped"])
}

func TestCalcViolationFeeQuotaSaturates(t *testing.T) {
	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500_000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	require.Equal(t, common.MaxQuota, calcViolationFeeQuota(1e20, 1))
}

func TestCalcOpenRouterCacheCreateTokensDoesNotWrap(t *testing.T) {
	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 500_000
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	got := CalcOpenRouterCacheCreateTokens(dto.Usage{Cost: math.Inf(1)}, hosttypes.PriceData{
		ModelRatio:         1,
		CacheCreationRatio: 2,
		CacheRatio:         1,
		CompletionRatio:    1,
	})
	require.Equal(t, -1, got)
}

// TestAttachQuotaSaturationPreservesExistingAdminInfo verifies the marker is
// merged into a pre-existing admin_info map without clobbering it.
func TestAttachQuotaSaturationPreservesExistingAdminInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(nil)

	relayInfo := &relaycommon.RelayInfo{
		QuotaClamp: &common.QuotaClamp{Op: "QuotaFromFloat", Kind: common.QuotaClampUnderflow, Clamped: common.MinQuota},
	}
	other := model.NewLogOther()
	other.SetAdmin("admin_username", "root")
	attachQuotaSaturation(ctx, relayInfo, other)

	adminInfo := other.Snapshot()["admin_info"].(map[string]any)
	require.Equal(t, "root", adminInfo["admin_username"], "existing admin_info fields preserved")
	require.NotNil(t, adminInfo["quota_saturation"])
}

// TestAttachQuotaSaturationNoClampNoMarker verifies the common case (no
// saturation) leaves the log untouched.
func TestAttachQuotaSaturationNoClampNoMarker(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(nil)

	relayInfo := &relaycommon.RelayInfo{QuotaClamp: nil}
	other := model.NewLogOther()
	other.SetPublic("model_price", 0.004)
	attachQuotaSaturation(ctx, relayInfo, other)

	_, hasAdmin := other.Snapshot()["admin_info"]
	require.False(t, hasAdmin, "no admin_info should be added when there is no clamp")
}

func TestPreConsumeBillingRejectsSaturatedQuotaBeforeDeduction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	info := &relaycommon.RelayInfo{
		QuotaClamp: &common.QuotaClamp{
			Op:       "QuotaFromFloat",
			Kind:     common.QuotaClampOverflow,
			Original: 1e30,
			Clamped:  common.MaxQuota,
		},
	}

	apiErr := PreConsumeBilling(c, common.MaxQuota, info)

	require.NotNil(t, apiErr)
	require.Equal(t, types.ErrorCodeModelPriceError, apiErr.GetErrorCode())
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	require.Same(t, info.QuotaClamp, apiErr.Err)
	var clamp *common.QuotaClamp
	require.ErrorAs(t, apiErr, &clamp)
	require.Same(t, info.QuotaClamp, clamp)
	require.Nil(t, info.Billing)
}

func TestVideoWalletQuotaReadFailure(t *testing.T) {
	previous := readVideoWalletQuota
	t.Cleanup(func() { readVideoWalletQuota = previous })
	readVideoWalletQuota = func(id int, fromDB bool) (int, error) {
		require.Equal(t, 17, id)
		require.False(t, fromDB)
		return 0, errors.New("wallet lookup unavailable")
	}
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no hold can be created without an authoritative wallet balance")
	}))
	defer server.Close()
	t.Setenv("DESIRECORE_VIDEO_POLICY_URL", server.URL)
	t.Setenv("DESIRECORE_VIDEO_POLICY_TOKEN", strings.Repeat("t", 32))
	var id string
	denied := ReserveVideoQuota(t.Context(), 17, &id, 190, "zh-CN")
	require.NotNil(t, denied)
	require.Equal(t, http.StatusServiceUnavailable, denied.StatusCode)
	require.Empty(t, id)
}

func TestVideoWalletReservationLifecycle(t *testing.T) {
	const userID = 711
	requests := make(chan videoPolicyRequest, 16)
	policy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req videoPolicyRequest
		if err := common.DecodeJson(r.Body, &req); err != nil {
			t.Error(err)
			return
		}
		requests <- req
		switch req.TargetQuota {
		case 401:
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"trial_video_disabled"}`))
		case 402:
			w.WriteHeader(http.StatusBadGateway)
		case 403:
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"insufficient_quota"}`))
		default:
			_, _ = w.Write([]byte(`{"allowed":true}`))
		}
	}))
	defer policy.Close()
	t.Setenv("DESIRECORE_VIDEO_POLICY_URL", policy.URL)
	t.Setenv("DESIRECORE_VIDEO_POLICY_TOKEN", strings.Repeat("t", 32))
	for _, tc := range []struct {
		name    string
		target  int
		code    types.ErrorCode
		release bool
	}{
		{"initial policy denial", 401, "trial_video_disabled", false},
		{"uncertain reservation", 402, "video_policy_unavailable", true},
		{"ordinary funds exhausted", 403, types.ErrorCodeInsufficientUserQuota, false},
		{"token quota exhausted", 450, types.ErrorCodePreConsumeTokenQuotaFailed, true},
		{"request failed", 100, "", true},
		{"zero settlement", 110, "", true},
		{"same hold across retries", 120, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncate(t)
			seedUser(t, userID, 1000)
			seedToken(t, 1, userID, "video", 410)
			seedChannel(t, 1)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{VideoPolicy: true, UserId: userID, TokenId: 1, TokenKey: "video", OriginModelName: "video-alias", UsingGroup: "default", StartTime: time.Now(),
				RelayFormat: types.RelayFormatOpenAIResponses, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1},
				PriceData: hosttypes.PriceData{ModelRatio: 1, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1}}}
			info.UserSetting.BillingPreference = "wallet_only"
			denied := PreConsumeBilling(c, tc.target, info)
			require.NotEmpty(t, requests)
			hold := <-requests
			require.Equal(t, userID, hold.UserID)
			require.Equal(t, "reserve", hold.Operation)
			require.Equal(t, tc.target, hold.TargetQuota)
			require.Equal(t, common.GetPointer(1000), hold.WalletQuota)
			require.NoError(t, uuid.Validate(hold.ReservationID))
			if tc.code != "" {
				require.NotNil(t, denied)
				require.Equal(t, tc.code, denied.GetErrorCode())
				require.Empty(t, info.VideoReservationID)
			} else {
				require.Nil(t, denied)
				require.Equal(t, hold.ReservationID, info.VideoReservationID)
				require.Equal(t, 1000-tc.target, getUserQuota(t, userID))
				switch tc.target {
				case 100:
					info.Billing.Refund(c)
					info.Billing.Refund(c)
				case 110:
					require.NoError(t, SettleBilling(c, info, 0))
				case 120:
					require.Nil(t, PreConsumeBilling(c, 200, info))
					require.Nil(t, PreConsumeBilling(c, 150, info))
					require.Len(t, requests, 1)
					hold.TargetQuota = 200
					hold.WalletQuota = common.GetPointer(880)
					require.Equal(t, hold, <-requests)
					PostTextConsumeQuota(c, info, &dto.Usage{PromptTokens: 170, TotalTokens: 170}, nil)
					log := getLastLog(t)
					require.Equal(t, 170, log.Quota)
					var other map[string]any
					require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
					require.Equal(t, hold.ReservationID, other["video_reservation_id"])
					require.Equal(t, true, other["video_charge"])
					require.Equal(t, 830, getUserQuota(t, userID))
					require.Equal(t, 240, getTokenRemainQuota(t, 1))
					require.Empty(t, requests)
					return
				}
			}
			if tc.release {
				require.Eventually(t, func() bool { return len(requests) > 0 }, time.Second, 5*time.Millisecond)
				require.Equal(t, videoPolicyRequest{UserID: userID, Operation: "release", ReservationID: hold.ReservationID}, <-requests)
			}
			require.Empty(t, requests)
			require.Equal(t, 1000, getUserQuota(t, userID))
			require.Eventually(t, func() bool { return getTokenRemainQuota(t, 1) == 410 }, time.Second, 5*time.Millisecond)
		})
	}
}

func TestPreConsumeBillingRejectsNegativeQuotaBeforeDeduction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	info := &relaycommon.RelayInfo{}

	apiErr := PreConsumeBilling(c, -1, info)

	require.NotNil(t, apiErr)
	require.Equal(t, types.ErrorCodeModelPriceError, apiErr.GetErrorCode())
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	require.Nil(t, info.Billing)
}
