package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	wsIntentGroupAndC2C = 1 << 25
	wsHelloTimeout      = 15 * time.Second

	wsStateDisabled     = "disabled"
	wsStateConnecting   = "connecting"
	wsStateConnected    = "connected"
	wsStateReconnecting = "reconnecting"
)

var wsReconnectBackoff = []time.Duration{
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
	60 * time.Second,
}

// BotCallbacks receives inbound events from the WebSocket gateway.
type BotCallbacks struct {
	OnC2CMessage func(appID, recipientOpenID, messageID string)
	OnBotName    func(appID, botName string)
}

// WSStatus is a snapshot of the WebSocket connection used by the health page.
type WSStatus struct {
	State            string `json:"state"` // disabled, connecting, connected, reconnecting
	Connected        bool   `json:"connected"`
	ConnectedAt      int64  `json:"connected_at"`
	LastEventAt      int64  `json:"last_event_at"`
	LastHeartbeatAck int64  `json:"last_heartbeat_ack"`
	Reconnects       int    `json:"reconnects"`
	LastError        string `json:"last_error"`
}

// BotRunner keeps a single QQ bot WebSocket connection alive.
// It captures the recipient OpenID from inbound C2C messages and reports connection health.
type BotRunner struct {
	qqClient  *QQClient
	callbacks BotCallbacks
	logger    *slog.Logger

	stateMutex sync.Mutex
	cancel     context.CancelFunc
	done       chan struct{}
	status     WSStatus
}

// NewBotRunner creates a bot runner.
func NewBotRunner(qqClient *QQClient, callbacks BotCallbacks, logger *slog.Logger) *BotRunner {
	if logger == nil {
		logger = slog.Default()
	}
	return &BotRunner{
		qqClient:  qqClient,
		callbacks: callbacks,
		logger:    logger,
		status:    WSStatus{State: wsStateDisabled},
	}
}

// Start stops any previous connection and starts a new connection loop.
func (runner *BotRunner) Start(config BotConfig) {
	runner.Stop()

	connectionContext, cancelConnection := context.WithCancel(context.Background())
	connectionDone := make(chan struct{})

	runner.stateMutex.Lock()
	runner.cancel = cancelConnection
	runner.done = connectionDone
	runner.status = WSStatus{State: wsStateConnecting}
	runner.stateMutex.Unlock()

	go func() {
		defer close(connectionDone)
		runner.run(connectionContext, config)
	}()
}

// Stop cancels the connection loop and waits for it to exit.
func (runner *BotRunner) Stop() {
	runner.stateMutex.Lock()
	cancelConnection := runner.cancel
	connectionDone := runner.done
	runner.cancel = nil
	runner.done = nil
	runner.status = WSStatus{State: wsStateDisabled}
	runner.stateMutex.Unlock()

	if cancelConnection != nil {
		cancelConnection()
	}
	if connectionDone != nil {
		<-connectionDone
	}
}

// Status returns a snapshot of the current connection state.
func (runner *BotRunner) Status() WSStatus {
	runner.stateMutex.Lock()
	defer runner.stateMutex.Unlock()
	if runner.status.State == "" {
		return WSStatus{State: wsStateDisabled}
	}
	return runner.status
}

func (runner *BotRunner) run(ctx context.Context, config BotConfig) {
	reconnectAttempt := 0
	session := &wsSession{}

	for {
		if ctx.Err() != nil {
			return
		}

		wasReady, err := runner.connectOnce(ctx, config, session)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("连接已断开")
		}

		if wasReady {
			reconnectAttempt = 0
		}
		reconnectDelay := wsReconnectBackoff[len(wsReconnectBackoff)-1]
		if reconnectAttempt < len(wsReconnectBackoff) {
			reconnectDelay = wsReconnectBackoff[reconnectAttempt]
		}
		if !wasReady {
			reconnectAttempt++
		}

		runner.markReconnecting(err)
		runner.logger.Warn(
			"QQ WebSocket 已断开，稍后重连",
			"app_id", config.AppID,
			"delay", reconnectDelay.String(),
			"error", err,
		)

		reconnectTimer := time.NewTimer(reconnectDelay)
		select {
		case <-ctx.Done():
			reconnectTimer.Stop()
			return
		case <-reconnectTimer.C:
		}
	}
}

func (runner *BotRunner) markConnected() {
	runner.stateMutex.Lock()
	defer runner.stateMutex.Unlock()
	status := runner.status
	status.State = wsStateConnected
	status.Connected = true
	status.ConnectedAt = time.Now().UnixMilli()
	status.LastError = ""
	runner.status = status
}

func (runner *BotRunner) markReconnecting(connectionError error) {
	runner.stateMutex.Lock()
	defer runner.stateMutex.Unlock()
	status := runner.status
	status.State = wsStateReconnecting
	status.Connected = false
	status.ConnectedAt = 0
	status.LastError = connectionError.Error()
	status.Reconnects++
	runner.status = status
}

func (runner *BotRunner) markEvent() {
	runner.stateMutex.Lock()
	defer runner.stateMutex.Unlock()
	runner.status.LastEventAt = time.Now().UnixMilli()
}

func (runner *BotRunner) markHeartbeatAck() {
	runner.stateMutex.Lock()
	defer runner.stateMutex.Unlock()
	runner.status.LastHeartbeatAck = time.Now().UnixMilli()
}

type wsFrame struct {
	Operation int             `json:"op"`
	Sequence  *int64          `json:"s,omitempty"`
	Type      string          `json:"t,omitempty"`
	Data      json.RawMessage `json:"d,omitempty"`
}

type wsSession struct {
	mutex          sync.Mutex
	sessionID      string
	sequenceNumber int64
}

func (session *wsSession) snapshot() (string, int64) {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.sessionID, session.sequenceNumber
}

func (session *wsSession) sequence() int64 {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.sequenceNumber
}

func (session *wsSession) setSequence(sequenceNumber int64) {
	session.mutex.Lock()
	session.sequenceNumber = sequenceNumber
	session.mutex.Unlock()
}

func (session *wsSession) setSessionID(sessionID string) {
	session.mutex.Lock()
	session.sessionID = sessionID
	session.mutex.Unlock()
}

func (session *wsSession) clear() {
	session.mutex.Lock()
	session.sessionID = ""
	session.sequenceNumber = 0
	session.mutex.Unlock()
}

func parseHeartbeatInterval(data json.RawMessage) (time.Duration, error) {
	var helloPayload struct {
		HeartbeatInterval flexibleInt64 `json:"heartbeat_interval"`
	}
	if err := json.Unmarshal(data, &helloPayload); err != nil {
		return 0, fmt.Errorf("解析 HELLO 心跳间隔失败: %w", err)
	}
	if helloPayload.HeartbeatInterval <= 0 {
		return 0, errors.New("QQ 网关返回了无效的心跳间隔")
	}
	heartbeatInterval := time.Duration(helloPayload.HeartbeatInterval) * time.Millisecond
	if heartbeatInterval < time.Second {
		heartbeatInterval = time.Second
	}
	if heartbeatInterval > 5*time.Minute {
		heartbeatInterval = 5 * time.Minute
	}
	return heartbeatInterval, nil
}

// connectOnce runs one WebSocket connection until it fails or is cancelled.
// The returned bool reports whether the connection reached READY/RESUMED.
func (runner *BotRunner) connectOnce(ctx context.Context, config BotConfig, session *wsSession) (bool, error) {
	gatewayURL, err := runner.qqClient.GatewayURL(ctx, config.AppID, config.AppSecret)
	if err != nil {
		return false, err
	}

	dialer := websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		Proxy:            http.ProxyFromEnvironment,
	}
	connection, httpResponse, err := dialer.DialContext(ctx, gatewayURL, nil)
	if err != nil {
		if httpResponse != nil && httpResponse.Body != nil {
			httpResponse.Body.Close()
		}
		return false, fmt.Errorf("连接 QQ WebSocket 失败: %w", err)
	}
	defer connection.Close()
	connection.SetReadLimit(1 << 20)

	stopClosing := context.AfterFunc(ctx, func() { connection.Close() })
	defer stopClosing()

	// The first frame must be HELLO (op 10).
	if err := connection.SetReadDeadline(time.Now().Add(wsHelloTimeout)); err != nil {
		return false, fmt.Errorf("设置读取超时失败: %w", err)
	}
	_, helloBytes, err := connection.ReadMessage()
	if err != nil {
		return false, fmt.Errorf("等待 QQ 网关 HELLO 失败: %w", err)
	}
	var helloFrame wsFrame
	if err := json.Unmarshal(helloBytes, &helloFrame); err != nil {
		return false, fmt.Errorf("解析 QQ 网关 HELLO 失败: %w", err)
	}
	if helloFrame.Operation != 10 {
		return false, fmt.Errorf("QQ 网关首帧异常（op=%d）", helloFrame.Operation)
	}
	heartbeatInterval, err := parseHeartbeatInterval(helloFrame.Data)
	if err != nil {
		return false, err
	}

	accessToken, err := runner.qqClient.AccessToken(ctx, config.AppID, config.AppSecret)
	if err != nil {
		return false, err
	}

	var writeMutex sync.Mutex
	writeFrame := func(frame any) error {
		writeMutex.Lock()
		defer writeMutex.Unlock()
		if err := connection.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return err
		}
		return connection.WriteJSON(frame)
	}

	if sessionID, sequence := session.snapshot(); sessionID != "" {
		err = writeFrame(map[string]any{
			"op": 6,
			"d": map[string]any{
				"token":      "QQBot " + accessToken,
				"session_id": sessionID,
				"seq":        sequence,
			},
		})
	} else {
		err = writeFrame(map[string]any{
			"op": 2,
			"d": map[string]any{
				"token":   "QQBot " + accessToken,
				"intents": wsIntentGroupAndC2C,
				"shard":   []int{0, 1},
			},
		})
	}
	if err != nil {
		return false, fmt.Errorf("发送 QQ 网关鉴权失败: %w", err)
	}
	if err := connection.SetReadDeadline(time.Time{}); err != nil {
		return false, fmt.Errorf("清除读取超时失败: %w", err)
	}

	heartbeatContext, cancelHeartbeat := context.WithCancel(ctx)
	defer cancelHeartbeat()

	var heartbeatMutex sync.Mutex
	awaitingHeartbeatAck := false
	go func() {
		heartbeatTicker := time.NewTicker(heartbeatInterval)
		defer heartbeatTicker.Stop()
		for {
			select {
			case <-heartbeatContext.Done():
				return
			case <-heartbeatTicker.C:
				heartbeatMutex.Lock()
				if awaitingHeartbeatAck {
					heartbeatMutex.Unlock()
					runner.logger.Warn("QQ WebSocket 心跳超时，准备重连", "app_id", config.AppID)
					connection.Close()
					return
				}
				awaitingHeartbeatAck = true
				heartbeatMutex.Unlock()

				if err := writeFrame(map[string]any{"op": 1, "d": session.sequence()}); err != nil {
					connection.Close()
					return
				}
			}
		}
	}()

	connectionReady := false
	for {
		_, messageBytes, err := connection.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return connectionReady, ctx.Err()
			}
			if websocket.IsCloseError(err, 4004) {
				runner.qqClient.InvalidateToken(config.AppID, config.AppSecret)
				session.clear()
			} else if websocket.IsCloseError(err, 4006, 4007, 4009) {
				session.clear()
			}
			return connectionReady, fmt.Errorf("QQ WebSocket 连接中断: %w", err)
		}

		var frame wsFrame
		if err := json.Unmarshal(messageBytes, &frame); err != nil {
			runner.logger.Warn("忽略无法解析的 QQ 网关消息", "error", err)
			continue
		}
		if frame.Sequence != nil {
			session.setSequence(*frame.Sequence)
		}

		switch frame.Operation {
		case 0: // DISPATCH
			switch frame.Type {
			case "READY":
				var readyPayload struct {
					SessionID string `json:"session_id"`
					User      struct {
						Username string `json:"username"`
					} `json:"user"`
				}
				_ = json.Unmarshal(frame.Data, &readyPayload)
				session.setSessionID(readyPayload.SessionID)
				connectionReady = true
				runner.markConnected()
				runner.logger.Info("QQ 机器人 WebSocket 已连接", "app_id", config.AppID)
				if readyPayload.User.Username != "" {
					runner.logger.Info("QQ 机器人已就绪", "app_id", config.AppID, "bot_name", readyPayload.User.Username)
					if runner.callbacks.OnBotName != nil {
						appID, botName := config.AppID, readyPayload.User.Username
						go runner.callbacks.OnBotName(appID, botName)
					}
				}
			case "RESUMED":
				connectionReady = true
				runner.markConnected()
				runner.logger.Info("QQ 机器人 WebSocket 会话已恢复", "app_id", config.AppID)
			case "C2C_MESSAGE_CREATE":
				var messageEvent struct {
					ID     string `json:"id"`
					Author struct {
						UserOpenID string `json:"user_openid"`
						ID         string `json:"id"`
					} `json:"author"`
				}
				_ = json.Unmarshal(frame.Data, &messageEvent)
				runner.markEvent()
				recipientOpenID := messageEvent.Author.UserOpenID
				if recipientOpenID == "" {
					recipientOpenID = messageEvent.Author.ID
				}
				if recipientOpenID != "" && runner.callbacks.OnC2CMessage != nil {
					appID, messageID := config.AppID, messageEvent.ID
					go runner.callbacks.OnC2CMessage(appID, recipientOpenID, messageID)
				}
			}
		case 1: // server requested heartbeat
			if err := writeFrame(map[string]any{"op": 1, "d": session.sequence()}); err != nil {
				return connectionReady, fmt.Errorf("响应 QQ 网关心跳失败: %w", err)
			}
		case 7: // RECONNECT
			return connectionReady, errors.New("QQ 网关要求重新连接")
		case 9: // INVALID_SESSION
			session.clear()
			return connectionReady, errors.New("QQ 网关会话失效，将重新鉴权")
		case 11: // HEARTBEAT_ACK
			heartbeatMutex.Lock()
			awaitingHeartbeatAck = false
			heartbeatMutex.Unlock()
			runner.markHeartbeatAck()
		}
	}
}
