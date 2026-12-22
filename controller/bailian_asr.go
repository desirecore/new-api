package controller

import (
	"net/http"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/bailianstream"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// BailianASRStream handles one server-to-server speech task. Only the channel
// selected by TokenAuth + Distribute may supply the upstream credential.
func BailianASRStream(c *gin.Context) {
	if !websocket.IsWebSocketUpgrade(c.Request) || c.GetHeader("Sec-WebSocket-Protocol") != "" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if c.GetHeader("Origin") != "" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	info := relaycommon.GenRelayInfoWs(c, nil)
	info.InitChannelMeta(c)
	if info.ChannelType != constant.ChannelTypeAli || info.ApiKey == "" ||
		helper.ModelMappedHelper(c, info, nil) != nil || info.UpstreamModelName != c.Query("model") ||
		info.OriginModelName != info.UpstreamModelName {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	info.IsStream = true
	common.SetContextKey(c, constant.ContextKeyIsStream, true)
	info.ForcePreConsume = true
	info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)
	billing, err := service.PrepareBailianASR(c, info)
	if err != nil {
		c.AbortWithStatus(http.StatusPaymentRequired)
		return
	}

	// Settle before delivering the final event. A failed upgrade, a lost
	// client, or a provider failure takes the same path with the last meter.
	var usage bailianstream.Usage
	finish := sync.OnceValue(func() error { return billing.Finish(usage) })
	defer func() {
		if finish() != nil {
			common.SysError("ASR settlement failed for request " + info.RequestId)
		}
	}()
	upgrader := websocket.Upgrader{}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	info.StreamStatus = relaycommon.NewStreamStatus()
	common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	usage, err = bailianstream.Run(c.Request.Context(), conn, bailianstream.Options{
		Model: info.OriginModelName, BaseURL: info.ChannelBaseUrl, APIKey: info.ApiKey,
		ReserveAudio: billing.ReserveAudio, FirstResult: info.SetFirstResponseTime,
		Reserve: func(snapshot bailianstream.Usage) error {
			usage = snapshot
			return billing.Reserve(snapshot)
		},
		Settle: func(snapshot bailianstream.Usage) error {
			usage = snapshot
			info.StreamStatus.MarkCompleted()
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
			return finish()
		},
	})
	if err != nil {
		info.StreamStatus.MarkFailed("asr_stream_failed", "relay_error", http.StatusBadGateway)
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, err)
	}
}
