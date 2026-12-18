package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

const (
	bindStatusPending   = 1
	bindStatusCompleted = 2
	bindStatusExpired   = 3

	qrPollInterval  = 2 * time.Second
	qrConnectFormat = "https://q.qq.com/qqbot/openclaw/connect.html?task_id=%s&_wv=2"
)

// OnboardClient talks to the QQ Open Platform QR bind-task endpoints.
// These are the same endpoints used by the official OpenClaw QQ bot CLI and Hermes.
type OnboardClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

// NewOnboardClient creates a client for q.qq.com.
func NewOnboardClient() *OnboardClient {
	return &OnboardClient{
		BaseURL:    "https://q.qq.com",
		HTTPClient: &http.Client{Timeout: 15 * time.Second},
	}
}

type portalEnvelope struct {
	ReturnCode flexibleInt64   `json:"retcode"`
	Message    string          `json:"msg"`
	Data       json.RawMessage `json:"data"`
}

func (client *OnboardClient) postJSON(ctx context.Context, path string, requestPayload any) (portalEnvelope, error) {
	var envelope portalEnvelope
	encodedPayload, err := json.Marshal(requestPayload)
	if err != nil {
		return envelope, fmt.Errorf("编码请求失败: %w", err)
	}

	endpoint := strings.TrimRight(client.BaseURL, "/") + path
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encodedPayload))
	if err != nil {
		return envelope, fmt.Errorf("创建请求失败: %w", err)
	}
	// q.qq.com returns an anti-bot HTML page when Accept is not application/json.
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", userAgent)

	response, err := client.HTTPClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return envelope, ctx.Err()
		}
		return envelope, fmt.Errorf("请求 QQ 开放平台失败: %w", err)
	}
	defer response.Body.Close()

	responseBytes, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return envelope, fmt.Errorf("读取 QQ 开放平台响应失败: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return envelope, fmt.Errorf("QQ 开放平台返回 HTTP %d", response.StatusCode)
	}
	if err := json.Unmarshal(responseBytes, &envelope); err != nil {
		return envelope, fmt.Errorf("解析 QQ 开放平台响应失败: %w", err)
	}
	if envelope.ReturnCode != 0 {
		errorMessage := strings.TrimSpace(envelope.Message)
		if errorMessage == "" {
			errorMessage = "未知错误"
		}
		return envelope, fmt.Errorf("QQ 开放平台返回错误（retcode %d）：%s", envelope.ReturnCode, errorMessage)
	}
	return envelope, nil
}

// CreateBindTask asks q.qq.com for a new QR bind task.
func (client *OnboardClient) CreateBindTask(ctx context.Context) (taskID, keyBase64 string, err error) {
	keyBytes, err := randomBytes(32)
	if err != nil {
		return "", "", fmt.Errorf("生成绑定密钥失败: %w", err)
	}
	keyBase64 = base64.StdEncoding.EncodeToString(keyBytes)

	envelope, err := client.postJSON(ctx, "/lite/create_bind_task", map[string]string{"key": keyBase64})
	if err != nil {
		return "", "", err
	}
	var taskPayload struct {
		TaskID flexibleString `json:"task_id"`
	}
	if err := json.Unmarshal(envelope.Data, &taskPayload); err != nil {
		return "", "", fmt.Errorf("解析绑定任务失败: %w", err)
	}
	if taskPayload.TaskID == "" {
		return "", "", errors.New("QQ 开放平台未返回 task_id")
	}
	return string(taskPayload.TaskID), keyBase64, nil
}

// BindPoll is one poll result from q.qq.com.
type BindPoll struct {
	Status          int
	AppID           string
	EncryptedSecret string
	RecipientOpenID string
}

// PollBindResult queries the current state of a QR bind task.
func (client *OnboardClient) PollBindResult(ctx context.Context, taskID string) (BindPoll, error) {
	envelope, err := client.postJSON(ctx, "/lite/poll_bind_result", map[string]string{"task_id": taskID})
	if err != nil {
		return BindPoll{}, err
	}
	var pollPayload struct {
		Status          flexibleInt64  `json:"status"`
		BotAppID        flexibleString `json:"bot_appid"`
		EncryptedSecret string         `json:"bot_encrypt_secret"`
		UserOpenID      flexibleString `json:"user_openid"`
	}
	if err := json.Unmarshal(envelope.Data, &pollPayload); err != nil {
		return BindPoll{}, fmt.Errorf("解析扫码结果失败: %w", err)
	}
	return BindPoll{
		Status:          int(pollPayload.Status),
		AppID:           string(pollPayload.BotAppID),
		EncryptedSecret: pollPayload.EncryptedSecret,
		RecipientOpenID: string(pollPayload.UserOpenID),
	}, nil
}

// BuildConnectURL returns the QR target URL (same page as the official OpenClaw flow).
func BuildConnectURL(taskID string) string {
	return fmt.Sprintf(qrConnectFormat, url.QueryEscape(taskID))
}

// DecryptBindSecret decrypts bot_encrypt_secret.
// Layout after base64 decoding: IV (12 bytes) || ciphertext || GCM tag (16 bytes).
func DecryptBindSecret(encryptedBase64, keyBase64 string) (string, error) {
	key, err := base64.StdEncoding.DecodeString(keyBase64)
	if err != nil {
		return "", fmt.Errorf("解码绑定密钥失败: %w", err)
	}
	if len(key) != 32 {
		return "", fmt.Errorf("绑定密钥长度无效: %d", len(key))
	}
	ciphertextWithNonce, err := base64.StdEncoding.DecodeString(encryptedBase64)
	if err != nil {
		return "", fmt.Errorf("解码加密密钥失败: %w", err)
	}
	if len(ciphertextWithNonce) < 12+16 {
		return "", errors.New("加密密钥数据长度无效")
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("初始化解密器失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("初始化解密器失败: %w", err)
	}
	plaintext, err := gcm.Open(nil, ciphertextWithNonce[:12], ciphertextWithNonce[12:], nil)
	if err != nil {
		return "", errors.New("解密机器人密钥失败")
	}
	appSecret := strings.TrimSpace(string(plaintext))
	if appSecret == "" {
		return "", errors.New("解密后的机器人密钥为空")
	}
	return appSecret, nil
}

// EncryptBindSecret is the inverse of DecryptBindSecret. It is used by tests.
func EncryptBindSecret(appSecret, keyBase64 string) (string, error) {
	key, err := base64.StdEncoding.DecodeString(keyBase64)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce, err := randomBytes(gcm.NonceSize())
	if err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, nonce, []byte(appSecret), nil)
	encryptedBytes := append(nonce, sealed...)
	return base64.StdEncoding.EncodeToString(encryptedBytes), nil
}

func renderQRCodePNG(content string) ([]byte, error) {
	pngBytes, err := qrcode.Encode(content, qrcode.Medium, 320)
	if err != nil {
		return nil, fmt.Errorf("生成二维码图片失败: %w", err)
	}
	return pngBytes, nil
}

// QRView is the browser-facing state of the active QR bind session.
type QRView struct {
	State   string `json:"state"` // none, pending, completed, expired, error
	QRImage string `json:"qr_image,omitempty"`
	QRURL   string `json:"qr_url,omitempty"`
	Error   string `json:"error,omitempty"`
}

type qrSession struct {
	taskID         string
	state          string
	qrImageDataURL string
	qrURL          string
	errorMessage   string
	cancelPolling  context.CancelFunc
}

func (session *qrSession) view() QRView {
	view := QRView{State: session.state, QRURL: session.qrURL, Error: session.errorMessage}
	if session.state == "pending" {
		view.QRImage = session.qrImageDataURL
	}
	return view
}

// OnboardManager owns at most one active QR bind session.
type OnboardManager struct {
	client          *OnboardClient
	completeBinding func(ctx context.Context, appID, appSecret, recipientOpenID string) error
	logger          *slog.Logger
	pollInterval    time.Duration

	sessionMutex sync.Mutex
	session      *qrSession
}

// NewOnboardManager creates a QR onboarding manager.
func NewOnboardManager(
	client *OnboardClient,
	completeBinding func(ctx context.Context, appID, appSecret, recipientOpenID string) error,
	logger *slog.Logger,
) *OnboardManager {
	if logger == nil {
		logger = slog.Default()
	}
	return &OnboardManager{
		client:          client,
		completeBinding: completeBinding,
		logger:          logger,
		pollInterval:    qrPollInterval,
	}
}

// Start creates a new bind task and begins polling. Any previous session is cancelled.
func (manager *OnboardManager) Start(ctx context.Context) (QRView, error) {
	taskID, keyBase64, err := manager.client.CreateBindTask(ctx)
	if err != nil {
		return QRView{}, err
	}
	qrURL := BuildConnectURL(taskID)
	qrPNGBytes, err := renderQRCodePNG(qrURL)
	if err != nil {
		return QRView{}, err
	}

	pollingContext, cancelPolling := context.WithCancel(context.Background())
	session := &qrSession{
		taskID:         taskID,
		state:          "pending",
		qrImageDataURL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(qrPNGBytes),
		qrURL:          qrURL,
		cancelPolling:  cancelPolling,
	}

	manager.sessionMutex.Lock()
	if manager.session != nil && manager.session.cancelPolling != nil {
		manager.session.cancelPolling()
	}
	manager.session = session
	view := session.view()
	manager.sessionMutex.Unlock()

	go func() {
		defer cancelPolling()
		manager.poll(pollingContext, session, keyBase64)
	}()
	return view, nil
}

// Current returns the active session state, or state "none".
func (manager *OnboardManager) Current() QRView {
	manager.sessionMutex.Lock()
	defer manager.sessionMutex.Unlock()
	if manager.session == nil {
		return QRView{State: "none"}
	}
	return manager.session.view()
}

// Stop cancels the active polling goroutine.
func (manager *OnboardManager) Stop() {
	manager.sessionMutex.Lock()
	session := manager.session
	manager.session = nil
	manager.sessionMutex.Unlock()
	if session != nil && session.cancelPolling != nil {
		session.cancelPolling()
	}
}

func (manager *OnboardManager) finish(session *qrSession, state, errorMessage string) {
	manager.sessionMutex.Lock()
	defer manager.sessionMutex.Unlock()
	if manager.session != session {
		return
	}
	session.state = state
	session.errorMessage = errorMessage
}

func (manager *OnboardManager) poll(ctx context.Context, session *qrSession, keyBase64 string) {
	ticker := time.NewTicker(manager.pollInterval)
	defer ticker.Stop()

	consecutiveErrors := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		pollContext, cancelPoll := context.WithTimeout(ctx, 10*time.Second)
		pollResult, err := manager.client.PollBindResult(pollContext, session.taskID)
		cancelPoll()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			consecutiveErrors++
			manager.logger.Warn("查询 QQ 扫码结果失败", "attempt", consecutiveErrors, "error", err)
			if consecutiveErrors >= 3 {
				manager.finish(session, "error", "查询扫码结果失败："+err.Error())
				return
			}
			continue
		}
		consecutiveErrors = 0

		switch pollResult.Status {
		case 0, bindStatusPending:
			continue
		case bindStatusExpired:
			manager.finish(session, "expired", "")
			return
		case bindStatusCompleted:
			appSecret, err := DecryptBindSecret(pollResult.EncryptedSecret, keyBase64)
			if err != nil {
				manager.finish(session, "error", err.Error())
				return
			}
			if pollResult.AppID == "" {
				manager.finish(session, "error", "扫码结果缺少 AppID")
				return
			}

			// Hold the manager lock across completion so a new QR task cannot
			// interleave with saving this bot's credentials.
			manager.sessionMutex.Lock()
			if manager.session != session {
				manager.sessionMutex.Unlock()
				return
			}
			completeContext, cancelComplete := context.WithTimeout(context.Background(), 30*time.Second)
			err = manager.completeBinding(completeContext, pollResult.AppID, appSecret, pollResult.RecipientOpenID)
			cancelComplete()
			if err != nil {
				session.state = "error"
				session.errorMessage = "保存机器人配置失败：" + err.Error()
				manager.sessionMutex.Unlock()
				manager.logger.Error("保存扫码绑定的机器人失败", "error", err)
				return
			}
			session.state = "completed"
			session.errorMessage = ""
			manager.sessionMutex.Unlock()
			manager.logger.Info("QQ 机器人扫码接入完成", "app_id", pollResult.AppID)
			return
		default:
			manager.finish(session, "error", fmt.Sprintf("未知的扫码绑定状态：%d", pollResult.Status))
			return
		}
	}
}
