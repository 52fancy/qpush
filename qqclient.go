package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultAPIBase  = "https://api.sgroup.qq.com"
	defaultTokenURL = "https://bots.qq.com/app/getAppAccessToken"
)

var userAgent = "qpush/" + Version

// QQAPIError is an error returned by the QQ Open Platform.
type QQAPIError struct {
	Status  int
	Code    string
	Message string
}

func (apiError *QQAPIError) Error() string {
	message := strings.TrimSpace(apiError.Message)
	if message == "" {
		message = http.StatusText(apiError.Status)
	}
	if apiError.Code != "" && apiError.Code != "0" {
		return fmt.Sprintf("QQ API 返回错误（HTTP %d，code %s）：%s", apiError.Status, apiError.Code, message)
	}
	return fmt.Sprintf("QQ API 返回错误（HTTP %d）：%s", apiError.Status, message)
}

// flexibleInt64 accepts either a JSON number or a numeric string.
type flexibleInt64 int64

func (value *flexibleInt64) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "null" || text == "" {
		*value = 0
		return nil
	}
	text = strings.Trim(text, `"`)
	if text == "" {
		*value = 0
		return nil
	}
	parsedValue, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid integer %q", text)
	}
	*value = flexibleInt64(parsedValue)
	return nil
}

// flexibleString accepts either a JSON string or a JSON number.
type flexibleString string

func (value *flexibleString) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "null" || text == "" {
		*value = ""
		return nil
	}
	if text[0] == '"' {
		var parsedValue string
		if err := json.Unmarshal(data, &parsedValue); err != nil {
			return err
		}
		*value = flexibleString(parsedValue)
		return nil
	}
	*value = flexibleString(text)
	return nil
}

// QQClient talks to the QQ Bot REST API and caches the app access token.
type QQClient struct {
	APIBase    string
	TokenURL   string
	HTTPClient *http.Client

	tokenMutex          sync.Mutex
	cachedToken         string
	cachedCredentialKey string
	tokenExpiresAt      time.Time
}

// NewQQClient creates a client with the fixed QQ Open Platform endpoints.
func NewQQClient() *QQClient {
	return &QQClient{
		APIBase:    defaultAPIBase,
		TokenURL:   defaultTokenURL,
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}
}

func credentialCacheKey(appID, appSecret string) string {
	return appID + "\x00" + appSecret
}

func (client *QQClient) requestJSON(
	ctx context.Context,
	httpMethod, endpoint, accessToken string,
	requestBody, responseBody any,
) (int, error) {
	var bodyReader io.Reader
	if requestBody != nil {
		encodedBody, err := json.Marshal(requestBody)
		if err != nil {
			return 0, fmt.Errorf("编码请求失败: %w", err)
		}
		bodyReader = bytes.NewReader(encodedBody)
	}

	request, err := http.NewRequestWithContext(ctx, httpMethod, endpoint, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("创建请求失败: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", userAgent)
	if requestBody != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if accessToken != "" {
		request.Header.Set("Authorization", "QQBot "+accessToken)
	}

	response, err := client.HTTPClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("请求 QQ 接口失败: %w", err)
	}
	defer response.Body.Close()

	responseBytes, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return response.StatusCode, fmt.Errorf("读取 QQ 接口响应失败: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return response.StatusCode, parseQQError(response.StatusCode, responseBytes)
	}
	if responseBody != nil {
		if err := json.Unmarshal(responseBytes, responseBody); err != nil {
			return response.StatusCode, fmt.Errorf("解析 QQ 接口响应失败: %w", err)
		}
	}
	return response.StatusCode, nil
}

func parseQQError(statusCode int, responseBytes []byte) error {
	var errorPayload struct {
		Code    flexibleString `json:"code"`
		ErrCode flexibleString `json:"err_code"`
		Message string         `json:"message"`
		Msg     string         `json:"msg"`
	}
	_ = json.Unmarshal(responseBytes, &errorPayload)

	errorCode := string(errorPayload.Code)
	if errorCode == "" {
		errorCode = string(errorPayload.ErrCode)
	}
	errorMessage := errorPayload.Message
	if errorMessage == "" {
		errorMessage = errorPayload.Msg
	}
	if errorMessage == "" && len(responseBytes) > 0 {
		fallbackText := strings.TrimSpace(string(responseBytes))
		if len([]rune(fallbackText)) > 160 {
			fallbackText = string([]rune(fallbackText)[:160]) + "…"
		}
		errorMessage = fallbackText
	}
	return &QQAPIError{Status: statusCode, Code: errorCode, Message: errorMessage}
}

// AccessToken returns a valid app access token, refreshing it when needed.
func (client *QQClient) AccessToken(ctx context.Context, appID, appSecret string) (string, error) {
	accessToken, _, err := client.fetchAccessToken(ctx, appID, appSecret, false)
	return accessToken, err
}

// TokenInfo reports whether a token for these credentials is cached.
func (client *QQClient) TokenInfo(appID, appSecret string) (expiresAt time.Time, cached bool) {
	client.tokenMutex.Lock()
	defer client.tokenMutex.Unlock()
	if client.cachedToken == "" || client.cachedCredentialKey != credentialCacheKey(appID, appSecret) {
		return time.Time{}, false
	}
	return client.tokenExpiresAt, true
}

// InvalidateToken drops the cached token for these credentials.
func (client *QQClient) InvalidateToken(appID, appSecret string) {
	client.tokenMutex.Lock()
	defer client.tokenMutex.Unlock()
	if client.cachedCredentialKey == credentialCacheKey(appID, appSecret) {
		client.cachedToken = ""
		client.cachedCredentialKey = ""
		client.tokenExpiresAt = time.Time{}
	}
}

func (client *QQClient) fetchAccessToken(
	ctx context.Context,
	appID, appSecret string,
	forceRefresh bool,
) (string, time.Time, error) {
	client.tokenMutex.Lock()
	defer client.tokenMutex.Unlock()

	cacheKey := credentialCacheKey(appID, appSecret)
	now := time.Now()
	if !forceRefresh && client.cachedToken != "" && client.cachedCredentialKey == cacheKey &&
		now.Add(60*time.Second).Before(client.tokenExpiresAt) {
		return client.cachedToken, client.tokenExpiresAt, nil
	}

	var tokenResponse struct {
		AccessToken string         `json:"access_token"`
		ExpiresIn   flexibleInt64  `json:"expires_in"`
		Code        flexibleString `json:"code"`
		Message     string         `json:"message"`
		Msg         string         `json:"msg"`
	}
	statusCode, err := client.requestJSON(ctx, http.MethodPost, client.TokenURL, "", map[string]string{
		"appId":        appID,
		"clientSecret": appSecret,
	}, &tokenResponse)
	if err != nil {
		var apiError *QQAPIError
		if errors.As(err, &apiError) &&
			(apiError.Status == http.StatusUnauthorized || apiError.Status == http.StatusForbidden) &&
			client.cachedCredentialKey == cacheKey {
			client.cachedToken = ""
			client.cachedCredentialKey = ""
			client.tokenExpiresAt = time.Time{}
		}
		return "", time.Time{}, err
	}
	if tokenResponse.AccessToken == "" {
		errorMessage := tokenResponse.Message
		if errorMessage == "" {
			errorMessage = tokenResponse.Msg
		}
		if errorMessage == "" {
			errorMessage = "响应中缺少 access_token"
		}
		return "", time.Time{}, &QQAPIError{
			Status:  statusCode,
			Code:    string(tokenResponse.Code),
			Message: errorMessage,
		}
	}

	expiresInSeconds := int64(tokenResponse.ExpiresIn)
	if expiresInSeconds <= 0 {
		expiresInSeconds = 7200
	}
	expiresAt := now.Add(time.Duration(expiresInSeconds) * time.Second)
	client.cachedToken = tokenResponse.AccessToken
	client.cachedCredentialKey = cacheKey
	client.tokenExpiresAt = expiresAt
	return client.cachedToken, expiresAt, nil
}

// GatewayURL asks QQ for the current WebSocket gateway URL.
func (client *QQClient) GatewayURL(ctx context.Context, appID, appSecret string) (string, error) {
	accessToken, _, err := client.fetchAccessToken(ctx, appID, appSecret, false)
	if err != nil {
		return "", err
	}

	var gatewayResponse struct {
		URL string `json:"url"`
	}
	if _, err := client.requestJSON(ctx, http.MethodGet, client.APIBase+"/gateway", accessToken, nil, &gatewayResponse); err != nil {
		var apiError *QQAPIError
		if errors.As(err, &apiError) && apiError.Status == http.StatusUnauthorized {
			client.InvalidateToken(appID, appSecret)
		}
		return "", err
	}
	if gatewayResponse.URL == "" {
		return "", errors.New("QQ 网关响应中缺少 url")
	}
	return gatewayResponse.URL, nil
}

// Probe forces a token refresh and verifies that the REST API is reachable.
func (client *QQClient) Probe(ctx context.Context, appID, appSecret string) (time.Time, error) {
	_, expiresAt, err := client.fetchAccessToken(ctx, appID, appSecret, true)
	if err != nil {
		return time.Time{}, err
	}
	if _, err := client.GatewayURL(ctx, appID, appSecret); err != nil {
		return time.Time{}, err
	}
	return expiresAt, nil
}

// SendC2CText sends a plain text message (msg_type=0) to a C2C user.
// When replyMessageID is non-empty the message is a passive reply to that inbound message.
func (client *QQClient) SendC2CText(
	ctx context.Context,
	appID, appSecret, recipientOpenID, messageText, replyMessageID string,
) (string, error) {
	accessToken, err := client.AccessToken(ctx, appID, appSecret)
	if err != nil {
		return "", err
	}

	messageBody := struct {
		Content     string `json:"content"`
		MessageType int    `json:"msg_type"`
		MessageID   string `json:"msg_id,omitempty"`
		MessageSeq  int    `json:"msg_seq,omitempty"`
	}{
		Content:     messageText,
		MessageType: 0,
	}
	if replyMessageID != "" {
		messageBody.MessageID = replyMessageID
		messageBody.MessageSeq = 1
	}

	endpoint := client.APIBase + "/v2/users/" + url.PathEscape(recipientOpenID) + "/messages"
	var messageResponse struct {
		ID      flexibleString `json:"id"`
		Code    flexibleString `json:"code"`
		Message string         `json:"message"`
	}
	statusCode, err := client.requestJSON(ctx, http.MethodPost, endpoint, accessToken, messageBody, &messageResponse)
	if err != nil {
		var apiError *QQAPIError
		if errors.As(err, &apiError) && apiError.Status == http.StatusUnauthorized {
			client.InvalidateToken(appID, appSecret)
		}
		return "", err
	}
	if string(messageResponse.Code) != "" && string(messageResponse.Code) != "0" && messageResponse.ID == "" {
		return "", &QQAPIError{
			Status:  statusCode,
			Code:    string(messageResponse.Code),
			Message: messageResponse.Message,
		}
	}
	return string(messageResponse.ID), nil
}
