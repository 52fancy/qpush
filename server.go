package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const contentSecurityPolicy = "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// Server exposes the web UI and JSON API.
type Server struct {
	service    *Service
	logger     *slog.Logger
	router     *http.ServeMux
	routes     map[string]map[string]http.HandlerFunc
	indexHTML  []byte
	stylesheet []byte
	script     []byte
}

// NewServer creates the HTTP server.
func NewServer(service *Service, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	indexHTML, err := fs.ReadFile(webFiles, "web/index.html")
	if err != nil {
		return nil, fmt.Errorf("读取内嵌网页失败: %w", err)
	}
	stylesheet, err := fs.ReadFile(webFiles, "web/app.css")
	if err != nil {
		return nil, fmt.Errorf("读取内嵌样式失败: %w", err)
	}
	script, err := fs.ReadFile(webFiles, "web/app.js")
	if err != nil {
		return nil, fmt.Errorf("读取内嵌脚本失败: %w", err)
	}

	server := &Server{
		service:    service,
		logger:     logger,
		router:     http.NewServeMux(),
		routes:     make(map[string]map[string]http.HandlerFunc),
		indexHTML:  indexHTML,
		stylesheet: stylesheet,
		script:     script,
	}

	// Public pages and authentication endpoints.
	server.handleRoute(http.MethodGet, "/", server.handleIndex)
	server.handleRoute(http.MethodGet, "/assets/app.css", server.handleStylesheet)
	server.handleRoute(http.MethodGet, "/assets/app.js", server.handleScript)
	server.handleRoute(http.MethodGet, "/healthz", server.handleHealthz)
	server.handleRoute(http.MethodGet, "/api/auth/status", server.handleAuthStatus)
	server.handleRoute(http.MethodPost, "/api/auth/setup", server.handleAuthSetup)
	server.handleRoute(http.MethodPost, "/api/auth/login", server.handleAuthLogin)
	server.handleRoute(http.MethodPost, "/api/auth/logout", server.handleAuthLogout)

	// Automation notification API: authenticated with the Bearer push token, not the admin session.
	server.handleRoute(http.MethodPost, "/notific", server.handleNotify)

	// Management API: requires an authenticated admin session cookie.
	server.handleRoute(http.MethodGet, "/api/config", server.requireAuth(server.handleConfig))
	server.handleRoute(http.MethodGet, "/api/messages", server.requireAuth(server.handleMessages))
	server.handleRoute(http.MethodDelete, "/api/messages", server.requireAuth(server.handleClearMessages))
	server.handleRoute(http.MethodDelete, "/api/messages/", server.requireAuth(server.handleDeleteMessage))
	server.handleRoute(http.MethodGet, "/api/health", server.requireAuth(server.handleHealth))
	server.handleRoute(http.MethodPost, "/api/apikey/regenerate", server.requireAuth(server.handleRegenerateAPIKey))
	server.handleRoute(http.MethodPost, "/api/onboard/qr", server.requireAuth(server.handleQRStart))
	server.handleRoute(http.MethodGet, "/api/onboard/qr", server.requireAuth(server.handleQRCurrent))
	server.handleRoute(http.MethodPost, "/api/onboard/manual", server.requireAuth(server.handleManual))
	server.handleRoute(http.MethodPost, "/api/unbind", server.requireAuth(server.handleUnbind))
	server.handleRoute(http.MethodPost, "/api/recipient/reset", server.requireAuth(server.handleResetRecipient))

	server.mountRoutes()
	return server, nil
}

// handleRoute records a method handler for path. Paths are mounted once in mountRoutes
// using classic ServeMux patterns, so the flat module-less build behaves the same
// regardless of the Go runtime's ServeMux mode.
func (server *Server) handleRoute(httpMethod, path string, handler http.HandlerFunc) {
	if server.routes[path] == nil {
		server.routes[path] = make(map[string]http.HandlerFunc)
	}
	server.routes[path][httpMethod] = handler
}

func (server *Server) mountRoutes() {
	for path, methodHandlers := range server.routes {
		registeredPath := path
		handlers := methodHandlers
		server.router.HandleFunc(registeredPath, func(writer http.ResponseWriter, request *http.Request) {
			if registeredPath == "/" && request.URL.Path != "/" {
				http.NotFound(writer, request)
				return
			}
			if handler, exists := handlers[request.Method]; exists {
				handler(writer, request)
				return
			}
			allowedMethods := make([]string, 0, len(handlers))
			for method := range handlers {
				allowedMethods = append(allowedMethods, method)
			}
			sort.Strings(allowedMethods)
			writer.Header().Set("Allow", strings.Join(allowedMethods, ", "))
			writeError(writer, http.StatusMethodNotAllowed, "请求方法不被允许")
		})
	}
}

// Handler returns the root HTTP handler.
func (server *Server) Handler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		header := writer.Header()
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Content-Security-Policy", contentSecurityPolicy)
		if request.TLS != nil {
			header.Set("Strict-Transport-Security", "max-age=31536000")
		}
		server.router.ServeHTTP(writer, request)
	})
}

func writeJSON(writer http.ResponseWriter, statusCode int, payload any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(statusCode)
	_ = json.NewEncoder(writer).Encode(payload)
}

func writeError(writer http.ResponseWriter, statusCode int, message string) {
	writeJSON(writer, statusCode, map[string]any{"ok": false, "error": message})
}

func decodeJSON(
	writer http.ResponseWriter,
	request *http.Request,
	destination any,
	maxBytes int64,
) error {
	request.Body = http.MaxBytesReader(writer, request.Body, maxBytes)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			return errors.New("请求体过大")
		}
		if errors.Is(err, io.EOF) {
			return errors.New("请求体不能为空")
		}
		return fmt.Errorf("请求体格式错误：%w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("请求体只能包含一个 JSON 对象")
	}
	return nil
}

func (server *Server) handleIndex(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(server.indexHTML)
}

func (server *Server) handleStylesheet(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "text/css; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(server.stylesheet)
}

func (server *Server) handleScript(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(server.script)
}

func (server *Server) handleHealthz(writer http.ResponseWriter, request *http.Request) {
	writeJSON(writer, http.StatusOK, map[string]any{"status": "ok", "version": Version})
}

type configResponse struct {
	OK bool `json:"ok"`
	ConfigView
}

func (server *Server) handleConfig(writer http.ResponseWriter, request *http.Request) {
	view, err := server.service.Config(request.Context())
	if err != nil {
		server.logger.Error("读取配置失败", "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, configResponse{OK: true, ConfigView: view})
}

type qrResponse struct {
	OK bool `json:"ok"`
	QRView
}

func (server *Server) handleQRStart(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 20*time.Second)
	defer cancel()
	view, err := server.service.StartQR(ctx)
	if err != nil {
		server.logger.Warn("创建扫码绑定任务失败", "error", err)
		writeError(writer, http.StatusBadGateway, "创建扫码任务失败："+err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, qrResponse{OK: true, QRView: view})
}

func (server *Server) handleQRCurrent(writer http.ResponseWriter, request *http.Request) {
	writeJSON(writer, http.StatusOK, qrResponse{OK: true, QRView: server.service.CurrentQR()})
}

type manualRequest struct {
	AppID     string `json:"app_id"`
	AppSecret string `json:"app_secret"`
}

type manualResponse struct {
	OK             bool `json:"ok"`
	NeedsRecipient bool `json:"needs_recipient"`
}

func (server *Server) handleManual(writer http.ResponseWriter, request *http.Request) {
	var input manualRequest
	if err := decodeJSON(writer, request, &input, 16<<10); err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 25*time.Second)
	defer cancel()
	needsRecipient, err := server.service.SaveManualBot(ctx, input.AppID, input.AppSecret)
	if err != nil {
		server.logger.Warn("手动接入机器人失败", "error", err)
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, manualResponse{OK: true, NeedsRecipient: needsRecipient})
}

func (server *Server) handleUnbind(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 15*time.Second)
	defer cancel()
	if err := server.service.Unbind(ctx); err != nil {
		server.logger.Error("解绑机器人失败", "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (server *Server) handleResetRecipient(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 10*time.Second)
	defer cancel()
	if err := server.service.ResetBinding(ctx); err != nil {
		server.logger.Error("重置接收人失败", "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (server *Server) handleRegenerateAPIKey(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 10*time.Second)
	defer cancel()
	newKey, err := server.service.RegenerateAPIKey(ctx)
	if err != nil {
		server.logger.Error("重置 API 令牌失败", "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "api_key": newKey})
}

type messagesResponse struct {
	OK     bool      `json:"ok"`
	Items  []Message `json:"items"`
	Total  int       `json:"total"`
	Limit  int       `json:"limit"`
	Offset int       `json:"offset"`
}

func (server *Server) handleMessages(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	limit := 20
	if limitValue := query.Get("limit"); limitValue != "" {
		parsedLimit, err := strconv.Atoi(limitValue)
		if err != nil || parsedLimit <= 0 {
			writeError(writer, http.StatusBadRequest, "limit 参数无效")
			return
		}
		limit = parsedLimit
	}
	if limit > 100 {
		limit = 100
	}
	offset := 0
	if offsetValue := query.Get("offset"); offsetValue != "" {
		parsedOffset, err := strconv.Atoi(offsetValue)
		if err != nil || parsedOffset < 0 {
			writeError(writer, http.StatusBadRequest, "offset 参数无效")
			return
		}
		offset = parsedOffset
	}

	messages, totalCount, err := server.service.ListMessages(request.Context(), limit, offset)
	if err != nil {
		server.logger.Error("读取发送记录失败", "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, messagesResponse{
		OK:     true,
		Items:  messages,
		Total:  totalCount,
		Limit:  limit,
		Offset: offset,
	})
}

func (server *Server) handleDeleteMessage(writer http.ResponseWriter, request *http.Request) {
	rawID := strings.TrimPrefix(request.URL.Path, "/api/messages/")
	messageID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || messageID <= 0 {
		writeError(writer, http.StatusBadRequest, "记录 ID 无效")
		return
	}
	deleted, err := server.service.DeleteMessage(request.Context(), messageID)
	if err != nil {
		server.logger.Error("删除发送记录失败", "id", messageID, "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	if !deleted {
		writeError(writer, http.StatusNotFound, "发送记录不存在")
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "deleted": 1, "id": messageID})
}

func (server *Server) handleClearMessages(writer http.ResponseWriter, request *http.Request) {
	deletedCount, err := server.service.ClearMessages(request.Context())
	if err != nil {
		server.logger.Error("清空发送记录失败", "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true, "deleted": deletedCount})
}

type healthResponse struct {
	OK bool `json:"ok"`
	HealthView
}

func (server *Server) handleHealth(writer http.ResponseWriter, request *http.Request) {
	probe := request.URL.Query().Get("probe") == "1"
	view := server.service.Health(request.Context(), probe)
	writeJSON(writer, http.StatusOK, healthResponse{OK: true, HealthView: view})
}

type notifyResponse struct {
	OK          bool   `json:"ok"`
	ID          int64  `json:"id,omitempty"`
	Status      string `json:"status,omitempty"`
	QQMessageID string `json:"qq_msg_id,omitempty"`
	DurationMS  int64  `json:"duration_ms"`
	Error       string `json:"error,omitempty"`
	Warning     string `json:"warning,omitempty"`
}

func requestAPIKey(request *http.Request) string {
	if authorization := strings.TrimSpace(request.Header.Get("Authorization")); authorization != "" {
		const bearerPrefix = "Bearer "
		if len(authorization) > len(bearerPrefix) && strings.EqualFold(authorization[:len(bearerPrefix)], bearerPrefix) {
			return strings.TrimSpace(authorization[len(bearerPrefix):])
		}
		return ""
	}
	return strings.TrimSpace(request.Header.Get("X-API-Key"))
}

func (server *Server) handleNotify(writer http.ResponseWriter, request *http.Request) {
	if !server.service.ValidAPIKey(request.Context(), requestAPIKey(request)) {
		writer.Header().Set("WWW-Authenticate", `Bearer realm="qpush"`)
		writeError(writer, http.StatusUnauthorized, "访问令牌无效，请在请求头中携带 Authorization: Bearer <令牌>")
		return
	}

	var input PushInput
	if err := decodeJSON(writer, request, &input, 64<<10); err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}

	// Once accepted, finish the send even if the caller disconnects.
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	entry, err := server.service.Push(ctx, input)
	if err == nil {
		writeJSON(writer, http.StatusOK, notifyResponse{
			OK:          true,
			ID:          entry.ID,
			Status:      entry.Status,
			QQMessageID: entry.QQMessageID,
			DurationMS:  entry.DurationMS,
		})
		return
	}

	var validationError *ValidationError
	switch {
	case errors.As(err, &validationError):
		writeError(writer, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrNotConfigured), errors.Is(err, ErrRecipientNotBound):
		writeError(writer, http.StatusConflict, err.Error())
	case entry.Status == "failed":
		server.logger.Warn("推送消息失败", "id", entry.ID, "error", err)
		writeJSON(writer, http.StatusBadGateway, notifyResponse{
			OK:         false,
			ID:         entry.ID,
			Status:     entry.Status,
			DurationMS: entry.DurationMS,
			Error:      err.Error(),
		})
	case entry.Status == "sent":
		// Delivery succeeded; do not ask the caller to retry just because logging failed.
		server.logger.Error("消息已发送但记录失败", "error", err)
		writeJSON(writer, http.StatusOK, notifyResponse{
			OK:          true,
			ID:          entry.ID,
			Status:      entry.Status,
			QQMessageID: entry.QQMessageID,
			DurationMS:  entry.DurationMS,
			Warning:     err.Error(),
		})
	default:
		server.logger.Error("推送消息失败", "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
	}
}
