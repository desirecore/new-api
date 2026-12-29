package service

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/google/uuid"
)

const trialVideoDisabled = "trial_video_disabled"

type videoPolicyMessage string

func (m videoPolicyMessage) Error() string { return string(m) }

// Only this service's own safe messages may bypass vendor error rendering.
func IsVideoPolicyError(err error) bool {
	_, ok := err.(videoPolicyMessage)
	return ok
}

var readVideoWalletQuota = model.GetUserQuota

// Direct, dedicated transport: a shared proxy, redirect or cookie jar must
// never receive the policy credential. No request content is forwarded.
var videoPolicyClient = &http.Client{
	Timeout:       2 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport:     &http.Transport{IdleConnTimeout: 30 * time.Second, DisableCompression: true},
}

type videoPolicyRequest struct {
	UserID        int    `json:"newapiUserId"`
	Operation     string `json:"operation,omitempty"`
	ReservationID string `json:"reservationId,omitempty"`
	TargetQuota   int    `json:"targetQuota,omitempty"`
	WalletQuota   *int   `json:"walletQuota,omitempty"`
}

// CheckVideoAccess is an early rejection before dispatch. The final amount
// must still be authorized once the billing source and price are known.
func CheckVideoAccess(ctx context.Context, userID int, lang string) *types.NewAPIError {
	return checkVideoPolicy(ctx, videoPolicyRequest{UserID: userID}, lang)
}

// ReserveVideoQuota raises one charge's reservation to targetQuota. Retries
// use the same server-generated id until a log consumes it or it is released.
func ReserveVideoQuota(ctx context.Context, userID int, reservationID *string, targetQuota int, lang string) *types.NewAPIError {
	if targetQuota == 0 {
		return nil
	}
	if targetQuota < 0 || targetQuota > common.MaxQuota || !common.LogConsumeEnabled {
		common.SysError(common.LogText("video reservation requires positive quota and enabled consumption logs (user=%d quota=%d)", userID, targetQuota))
		return videoPolicyError(lang, "", 0)
	}
	// This is the gateway's actual available balance before this attempt.
	// It may reflect charges not yet observed by the downstream log cursor.
	walletQuota, err := readVideoWalletQuota(userID, false)
	if err != nil {
		return videoPolicyError(lang, "", 0)
	}
	id := *reservationID
	if id == "" {
		id = uuid.NewString()
	}
	req := videoPolicyRequest{UserID: userID, Operation: "reserve", ReservationID: id, TargetQuota: targetQuota, WalletQuota: &walletQuota}
	if denied := checkVideoPolicy(ctx, req, lang); denied != nil {
		// The service may have received the request before a timeout. Do
		// not undo a previous successful hold when only an increase fails.
		if *reservationID == "" && denied.StatusCode == http.StatusServiceUnavailable {
			ReleaseVideoQuota(userID, id)
		}
		return denied
	}
	*reservationID = id
	return nil
}

// ReleaseVideoQuota uses an independent deadline even when the client has
// disconnected. A failed release requires reconciliation by reservation id.
func ReleaseVideoQuota(userID int, reservationID string) {
	if reservationID == "" {
		return
	}
	req := videoPolicyRequest{UserID: userID, Operation: "release", ReservationID: reservationID}
	if reason, err := requestVideoAccess(context.Background(), req); err != nil || reason != "" {
		common.SysError(common.LogText("video reservation release requires reconciliation (user=%d reservation=%s)", userID, reservationID))
	}
}

// MarkVideoCharge tags each wallet consumption and refund for the ledger.
// Refunds refer to the original task and have no new reservation.
func MarkVideoCharge(other *model.LogOther, reservationID string) {
	other.SetPublic("video_charge", true)
	if reservationID != "" {
		other.SetPublic("video_reservation_id", reservationID)
	}
}

func checkVideoPolicy(ctx context.Context, req videoPolicyRequest, lang string) *types.NewAPIError {
	reason, err := requestVideoAccess(ctx, req)
	if err == nil && reason == "" {
		return nil
	}
	var remaining int
	if req.WalletQuota != nil {
		remaining = *req.WalletQuota
	}
	return videoPolicyError(lang, reason, remaining)
}

func videoPolicyError(lang, reason string, remaining int) *types.NewAPIError {
	lang = cmp.Or(lang, common.DefaultLanguage, i18n.LangZhCN)
	switch reason {
	case trialVideoDisabled:
		return types.NewErrorWithStatusCode(videoPolicyMessage(i18n.Translate(lang, i18n.MsgTrialVideoDisabled)), trialVideoDisabled, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	case "insufficient_quota":
		msg := i18n.Translate(lang, i18n.MsgQuotaUserInsufficient, map[string]any{"Remaining": logger.FormatQuota(remaining)})
		return types.NewErrorWithStatusCode(videoPolicyMessage(msg), types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	default:
		return types.NewErrorWithStatusCode(videoPolicyMessage(i18n.Translate(lang, i18n.MsgVideoPolicyUnavailable)), "video_policy_unavailable", http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
	}
}

func requestVideoAccess(ctx context.Context, request videoPolicyRequest) (string, error) {
	endpoint, token := os.Getenv("DESIRECORE_VIDEO_POLICY_URL"), os.Getenv("DESIRECORE_VIDEO_POLICY_TOKEN")
	failed := errors.New("video policy unavailable")
	if request.UserID <= 0 || len(strings.TrimSpace(token)) < 32 {
		return "", failed
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", failed
	}
	// Plain HTTP is for loopback and trusted in-cluster service networking only.
	host := u.Hostname()
	local := host == "localhost" || net.ParseIP(host).IsLoopback() || strings.HasSuffix(host, ".svc.cluster.local")
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return "", failed
	}
	body, err := common.Marshal(request)
	if err != nil {
		return "", failed
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", failed
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := videoPolicyClient.Do(req)
	if err != nil {
		return "", failed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", failed
	}
	const maxResponse = 1024
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(payload) > maxResponse {
		return "", failed
	}
	var result map[string]common.RawMessage
	// The only accepted values are booleans and a fixed reason with no
	// colon. Count separators to reject duplicate keys collapsed by a map.
	if common.Unmarshal(payload, &result) != nil || bytes.Count(payload, []byte(":")) != len(result) {
		return "", failed
	}
	if len(result) == 1 && string(result["allowed"]) == "true" {
		return "", nil
	}
	var reason string
	if len(result) == 2 && string(result["allowed"]) == "false" && common.Unmarshal(result["reason"], &reason) == nil && (reason == trialVideoDisabled || reason == "insufficient_quota") {
		return reason, nil
	}
	return "", failed
}
