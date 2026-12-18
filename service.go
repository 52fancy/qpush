package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Version is the gateway version, injectable with -ldflags "-X ...".
var Version = "0.1.0"

var (
	ErrNotConfigured     = errors.New("尚未接入 QQ 机器人，请先完成第一步")
	ErrRecipientNotBound = errors.New("尚未绑定接收人，请先向机器人发送一条消息")
)

func bindingConfirmationText(sentAt time.Time) string {
	return strings.Join([]string{
		"【绑定成功】",
		"自动化任务的推送消息将发送到这个 QQ 会话。\n可以在 qpush 网页的「健康检测」中发送一条测试消息。",
		timestampDivider + "\n" + formatTimestamp(sentAt),
	}, "\n")
}

// ConfigView is the browser-facing configuration summary. The AppSecret never leaves the server.
type ConfigView struct {
	Version               string   `json:"version"`
	Configured            bool     `json:"configured"`
	AppID                 string   `json:"app_id"`
	BotName               string   `json:"bot_name"`
	SecretSet             bool     `json:"secret_set"`
	RecipientBound        bool     `json:"recipient_bound"`
	RecipientOpenIDMasked string   `json:"recipient_openid_masked"`
	APIKey                string   `json:"api_key"`
	Gateway               WSStatus `json:"gateway"`
}

// Check is one item on the health page.
type Check struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// HealthView is the health page payload.
type HealthView struct {
	Healthy       bool     `json:"healthy"`
	Time          int64    `json:"time"`
	UptimeSeconds int64    `json:"uptime_sec"`
	Version       string   `json:"version"`
	Checks        []Check  `json:"checks"`
	Gateway       WSStatus `json:"gateway"`
	LastMessage   *Message `json:"last_message"`
	LastProbeAt   int64    `json:"last_probe_at"`
}

type probeSnapshot struct {
	checkedAt time.Time
	succeeded bool
	detail    string
}

// Service contains the gateway business logic.
type Service struct {
	store          *Store
	qqClient       *QQClient
	onboardManager *OnboardManager
	botRunner      *BotRunner
	authManager    *AuthManager
	logger         *slog.Logger

	startedAt time.Time

	// configMutex serializes config mutations and bot restarts.
	// bindingMutex serializes writes to the bot settings (including callbacks).
	// Lock order is always configMutex -> bindingMutex; callbacks only take bindingMutex.
	configMutex  sync.Mutex
	bindingMutex sync.Mutex

	probeMutex sync.Mutex
	lastProbe  *probeSnapshot
}

// NewService wires the store, QQ clients, onboarding manager and bot runner together.
func NewService(
	store *Store,
	qqClient *QQClient,
	onboardClient *OnboardClient,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	service := &Service{
		store:     store,
		qqClient:  qqClient,
		logger:    logger,
		startedAt: time.Now(),
	}
	service.authManager = NewAuthManager(store)
	service.botRunner = NewBotRunner(qqClient, BotCallbacks{
		OnC2CMessage: service.handleInboundMessage,
		OnBotName:    service.handleBotName,
	}, logger)
	service.onboardManager = NewOnboardManager(onboardClient, service.completeOnboardBinding, logger)
	return service
}

// Start ensures the API key exists and starts the bot connection if configured.
func (service *Service) Start(ctx context.Context) error {
	if _, err := service.store.EnsureAPIKey(ctx); err != nil {
		return err
	}
	config, err := service.store.LoadBotConfig(ctx)
	if err != nil {
		return err
	}
	if config.AppID != "" && config.AppSecret != "" {
		service.botRunner.Start(config)
	}
	return nil
}

// Stop stops the QR polling loop and the bot connection.
func (service *Service) Stop() {
	service.onboardManager.Stop()
	service.botRunner.Stop()
}

// Config returns the current configuration summary.
func (service *Service) Config(ctx context.Context) (ConfigView, error) {
	config, err := service.store.LoadBotConfig(ctx)
	if err != nil {
		return ConfigView{}, err
	}
	apiKey, err := service.store.EnsureAPIKey(ctx)
	if err != nil {
		return ConfigView{}, err
	}
	return ConfigView{
		Version:               Version,
		Configured:            config.AppID != "" && config.AppSecret != "",
		AppID:                 config.AppID,
		BotName:               config.BotName,
		SecretSet:             config.AppSecret != "",
		RecipientBound:        config.RecipientOpenID != "",
		RecipientOpenIDMasked: maskOpenID(config.RecipientOpenID),
		APIKey:                apiKey,
		Gateway:               service.botRunner.Status(),
	}, nil
}

func maskOpenID(openID string) string {
	if openID == "" {
		return ""
	}
	runes := []rune(openID)
	if len(runes) <= 10 {
		return "••••••"
	}
	return string(runes[:6]) + "…" + string(runes[len(runes)-4:])
}

// ValidAPIKey checks a push API token in constant time.
func (service *Service) ValidAPIKey(ctx context.Context, candidate string) bool {
	if candidate == "" {
		return false
	}
	storedKey, err := service.store.getSetting(ctx, settingAPIKey)
	if err != nil || storedKey == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(storedKey)) == 1
}

// RegenerateAPIKey replaces the push API token.
func (service *Service) RegenerateAPIKey(ctx context.Context) (string, error) {
	return service.store.RegenerateAPIKey(ctx)
}

// StartQR creates a new QR bind task.
func (service *Service) StartQR(ctx context.Context) (QRView, error) {
	return service.onboardManager.Start(ctx)
}

// CurrentQR returns the active QR session state.
func (service *Service) CurrentQR() QRView {
	return service.onboardManager.Current()
}

// SaveManualBot validates AppID/AppSecret against QQ and saves them.
// It reports whether the recipient still needs to send a message to the bot.
func (service *Service) SaveManualBot(ctx context.Context, appID, appSecret string) (needsRecipient bool, err error) {
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	if appID == "" || appSecret == "" {
		return false, newValidationError("AppID 和 AppSecret 不能为空")
	}
	if len(appID) > 64 || len(appSecret) > 512 {
		return false, newValidationError("AppID 或 AppSecret 长度异常")
	}

	// Validate the credentials with QQ before saving anything.
	if _, err := service.qqClient.AccessToken(ctx, appID, appSecret); err != nil {
		return false, fmt.Errorf("凭据校验失败：%w", err)
	}

	// The user chose manual setup, so abandon any pending QR session.
	// Call this before taking configMutex: a completing QR session takes the onboard lock then configMutex.
	service.onboardManager.Stop()

	operationContext, cancelOperation := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelOperation()

	service.configMutex.Lock()
	defer service.configMutex.Unlock()
	service.bindingMutex.Lock()

	previousConfig, err := service.store.LoadBotConfig(operationContext)
	if err != nil {
		service.bindingMutex.Unlock()
		return false, err
	}
	config := BotConfig{AppID: appID, AppSecret: appSecret}
	if previousConfig.AppID == appID {
		// OpenID is scoped to a bot, so keep the recipient only for the same AppID.
		config.RecipientOpenID = previousConfig.RecipientOpenID
		config.BotName = previousConfig.BotName
	}
	saveError := service.store.SaveBotConfig(operationContext, config)
	service.bindingMutex.Unlock()
	if saveError != nil {
		return false, saveError
	}

	service.botRunner.Start(config)
	service.clearProbe()
	return config.RecipientOpenID == "", nil
}

// completeOnboardBinding is called by the QR manager after a successful scan.
func (service *Service) completeOnboardBinding(ctx context.Context, appID, appSecret, recipientOpenID string) error {
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	recipientOpenID = strings.TrimSpace(recipientOpenID)
	if appID == "" || appSecret == "" {
		return errors.New("扫码结果缺少机器人凭据")
	}

	service.configMutex.Lock()
	defer service.configMutex.Unlock()
	service.bindingMutex.Lock()

	previousConfig, err := service.store.LoadBotConfig(ctx)
	if err != nil {
		service.bindingMutex.Unlock()
		return err
	}
	config := BotConfig{AppID: appID, AppSecret: appSecret}
	if previousConfig.AppID == appID {
		// Keep the existing recipient and bot name when re-binding the same bot.
		config.RecipientOpenID = previousConfig.RecipientOpenID
		config.BotName = previousConfig.BotName
	}
	if recipientOpenID != "" {
		config.RecipientOpenID = recipientOpenID
	}
	saveError := service.store.SaveBotConfig(ctx, config)
	service.bindingMutex.Unlock()
	if saveError != nil {
		return saveError
	}

	service.botRunner.Start(config)
	service.clearProbe()
	return nil
}

// Unbind stops the bot and removes its credentials and recipient binding. Logs are kept.
func (service *Service) Unbind(ctx context.Context) error {
	// Cancel any pending QR session first, without holding configMutex (see SaveManualBot).
	service.onboardManager.Stop()

	operationContext, cancelOperation := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelOperation()

	service.configMutex.Lock()
	defer service.configMutex.Unlock()
	service.bindingMutex.Lock()
	service.botRunner.Stop()
	err := service.store.ClearBotConfig(operationContext)
	service.bindingMutex.Unlock()
	if err != nil {
		return err
	}
	service.clearProbe()
	return nil
}

// ResetBinding clears only the recipient OpenID, so the next user who messages the bot is bound.
func (service *Service) ResetBinding(ctx context.Context) error {
	operationContext, cancelOperation := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelOperation()

	service.bindingMutex.Lock()
	defer service.bindingMutex.Unlock()
	return service.store.setSetting(operationContext, settingRecipientOpenID, "")
}

// handleInboundMessage binds the first user who sends a C2C message to the configured bot.
func (service *Service) handleInboundMessage(appID, recipientOpenID, messageID string) {
	if recipientOpenID == "" {
		return
	}
	operationContext, cancelOperation := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelOperation()

	service.bindingMutex.Lock()
	config, err := service.store.LoadBotConfig(operationContext)
	if err != nil {
		service.bindingMutex.Unlock()
		service.logger.Error("读取机器人配置失败，无法绑定接收人", "error", err)
		return
	}
	if config.AppID != appID || config.RecipientOpenID != "" {
		service.bindingMutex.Unlock()
		return
	}
	config.RecipientOpenID = recipientOpenID
	saveError := service.store.SaveBotConfig(operationContext, config)
	service.bindingMutex.Unlock()
	if saveError != nil {
		service.logger.Error("保存接收人绑定失败", "error", saveError)
		return
	}
	service.logger.Info("已绑定 QQ 接收人", "app_id", appID)

	// Send an immediate plain-text confirmation as a passive reply to the user's message.
	if messageID == "" {
		return
	}
	replyContext, cancelReply := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelReply()
	if _, err := service.qqClient.SendC2CText(
		replyContext, config.AppID, config.AppSecret, recipientOpenID, bindingConfirmationText(time.Now()), messageID,
	); err != nil {
		service.logger.Warn("发送绑定确认消息失败", "error", err)
	}
}

// handleBotName stores the bot display name reported in READY.
func (service *Service) handleBotName(appID, botName string) {
	botName = strings.TrimSpace(botName)
	if botName == "" {
		return
	}
	operationContext, cancelOperation := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelOperation()

	service.bindingMutex.Lock()
	defer service.bindingMutex.Unlock()
	config, err := service.store.LoadBotConfig(operationContext)
	if err != nil || config.AppID != appID || config.BotName == botName {
		return
	}
	config.BotName = botName
	if err := service.store.SaveBotConfig(operationContext, config); err != nil {
		service.logger.Warn("保存机器人名称失败", "error", err)
	}
}

// Push renders the structured input to plain text, sends it to the bound recipient and records the result.
func (service *Service) Push(ctx context.Context, input PushInput) (Message, error) {
	sentAt := time.Now()
	renderedMessage, err := renderPushMessage(input, sentAt)
	if err != nil {
		return Message{}, err
	}

	config, err := service.store.LoadBotConfig(ctx)
	if err != nil {
		return Message{}, err
	}
	if config.AppID == "" || config.AppSecret == "" {
		return Message{}, ErrNotConfigured
	}
	if config.RecipientOpenID == "" {
		return Message{}, ErrRecipientNotBound
	}

	qqMessageID, sendError := service.qqClient.SendC2CText(
		ctx, config.AppID, config.AppSecret, config.RecipientOpenID, renderedMessage.Text, "",
	)
	entry := Message{
		Title:       renderedMessage.Title,
		Content:     renderedMessage.Text,
		Status:      "sent",
		QQMessageID: qqMessageID,
		CreatedAt:   sentAt.UnixMilli(),
		DurationMS:  time.Since(sentAt).Milliseconds(),
	}
	if sendError != nil {
		entry.Status = "failed"
		entry.Error = sendError.Error()
	}

	recordContext, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelRecord()
	if err := service.store.AddMessage(recordContext, &entry); err != nil {
		service.logger.Error("写入发送记录失败", "error", err)
		if sendError == nil {
			return entry, fmt.Errorf("消息已发送，但写入发送记录失败：%w", err)
		}
		return entry, sendError
	}
	if sendError != nil {
		return entry, sendError
	}
	return entry, nil
}

// ListMessages returns the paginated delivery log.
func (service *Service) ListMessages(ctx context.Context, limit, offset int) ([]Message, int, error) {
	return service.store.ListMessages(ctx, limit, offset)
}

// DeleteMessage removes one delivery log row.
func (service *Service) DeleteMessage(ctx context.Context, messageID int64) (bool, error) {
	return service.store.DeleteMessage(ctx, messageID)
}

// ClearMessages removes all delivery log rows.
func (service *Service) ClearMessages(ctx context.Context) (int64, error) {
	return service.store.ClearMessages(ctx)
}

func (service *Service) clearProbe() {
	service.probeMutex.Lock()
	service.lastProbe = nil
	service.probeMutex.Unlock()
}

// Health builds the health-check view. When probe is true it refreshes the QQ token
// and verifies REST connectivity; otherwise it uses the last probe and local state.
func (service *Service) Health(ctx context.Context, probe bool) HealthView {
	now := time.Now()
	config, configError := service.store.LoadBotConfig(ctx)
	if configError != nil {
		service.logger.Error("健康检测读取配置失败", "error", configError)
	}

	if probe && configError == nil && config.AppID != "" && config.AppSecret != "" {
		probeContext, cancelProbe := context.WithTimeout(ctx, 10*time.Second)
		_, probeError := service.qqClient.Probe(probeContext, config.AppID, config.AppSecret)
		cancelProbe()
		result := &probeSnapshot{checkedAt: time.Now()}
		if probeError != nil {
			result.detail = probeError.Error()
		} else {
			result.succeeded = true
			result.detail = "访问令牌获取成功，QQ 接口连通"
		}
		service.probeMutex.Lock()
		service.lastProbe = result
		service.probeMutex.Unlock()
	}

	service.probeMutex.Lock()
	lastProbe := service.lastProbe
	service.probeMutex.Unlock()

	gatewayStatus := service.botRunner.Status()

	serviceOK := configError == nil
	serviceDetail := fmt.Sprintf("已运行 %s", formatUptime(now.Sub(service.startedAt)))
	if configError != nil {
		serviceDetail = "读取配置失败：" + configError.Error()
	}

	credentialsOK := false
	credentialsDetail := ""
	switch {
	case configError != nil:
		credentialsDetail = "无法读取机器人配置"
	case config.AppID == "" || config.AppSecret == "":
		credentialsDetail = "尚未接入 QQ 机器人"
	case lastProbe != nil:
		credentialsOK = lastProbe.succeeded
		credentialsDetail = lastProbe.detail
	default:
		if expiresAt, cached := service.qqClient.TokenInfo(config.AppID, config.AppSecret); cached && now.Before(expiresAt) {
			credentialsOK = true
			credentialsDetail = "访问令牌已缓存且在有效期内，尚未主动检测"
		} else {
			credentialsDetail = "尚未完成检测，请点击「重新检测」"
		}
	}

	recipientOK := config.RecipientOpenID != ""
	recipientDetail := "等待你向机器人发送任意消息"
	if recipientOK {
		recipientDetail = "已绑定接收人 " + maskOpenID(config.RecipientOpenID)
	}

	gatewayOK := config.AppID != "" && config.AppSecret != "" && gatewayStatus.Connected
	gatewayDetail := "未启动（尚未接入机器人）"
	if config.AppID != "" && config.AppSecret != "" {
		switch gatewayStatus.State {
		case wsStateConnected:
			gatewayDetail = "长连接已建立，心跳正常"
		case wsStateConnecting:
			gatewayDetail = "正在连接 QQ 网关…"
		case wsStateReconnecting:
			if gatewayStatus.LastError != "" {
				gatewayDetail = "正在重连：" + gatewayStatus.LastError
			} else {
				gatewayDetail = "正在重连…"
			}
		case wsStateDisabled:
			gatewayDetail = "未启动"
		default:
			gatewayDetail = "状态未知"
		}
	}

	checks := []Check{
		{Key: "service", Name: "网关服务", OK: serviceOK, Detail: serviceDetail},
		{Key: "credentials", Name: "QQ 机器人凭据", OK: credentialsOK, Detail: credentialsDetail},
		{Key: "recipient", Name: "接收人绑定", OK: recipientOK, Detail: recipientDetail},
		{Key: "gateway", Name: "WebSocket 长连接", OK: gatewayOK, Detail: gatewayDetail},
	}

	lastMessage, err := service.store.LastMessage(ctx)
	if err != nil {
		service.logger.Warn("健康检测读取最近发送记录失败", "error", err)
		lastMessage = nil
	}

	lastProbeAt := int64(0)
	if lastProbe != nil {
		lastProbeAt = lastProbe.checkedAt.UnixMilli()
	}
	return HealthView{
		Healthy:       serviceOK && credentialsOK && recipientOK && gatewayOK,
		Time:          now.UnixMilli(),
		UptimeSeconds: int64(now.Sub(service.startedAt).Seconds()),
		Version:       Version,
		Checks:        checks,
		Gateway:       gatewayStatus,
		LastMessage:   lastMessage,
		LastProbeAt:   lastProbeAt,
	}
}

func formatUptime(duration time.Duration) string {
	if duration < 0 {
		duration = 0
	}
	totalSeconds := int(duration.Seconds())
	days := totalSeconds / 86400
	hours := (totalSeconds % 86400) / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%d 天 %d 小时 %d 分钟", days, hours, minutes)
	case hours > 0:
		return fmt.Sprintf("%d 小时 %d 分钟", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%d 分钟 %d 秒", minutes, seconds)
	default:
		return fmt.Sprintf("%d 秒", seconds)
	}
}
