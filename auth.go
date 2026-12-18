package main

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	sessionCookieName      = "qpush_session"
	sessionLifetime        = 7 * 24 * time.Hour
	passwordHashAlgorithm  = "pbkdf2-sha256"
	passwordHashIterations = 600000
	passwordSaltLength     = 16
	passwordKeyLength      = 32
	minimumPasswordLength  = 6
	maximumPasswordLength  = 128
)

var (
	ErrPasswordAlreadySet = errors.New("登录密码已设置，请直接登录")
	ErrPasswordNotSet     = errors.New("尚未设置登录密码，请先完成初始化")
	ErrInvalidPassword    = errors.New("密码错误")
)

// AuthManager stores the admin password hash and keeps login sessions in memory.
type AuthManager struct {
	store *Store

	setupMutex   sync.Mutex
	sessionMutex sync.Mutex
	sessions     map[string]time.Time
}

// NewAuthManager creates an authentication manager backed by store.
func NewAuthManager(store *Store) *AuthManager {
	return &AuthManager{
		store:    store,
		sessions: make(map[string]time.Time),
	}
}

// PasswordSet reports whether an admin password has been configured.
func (manager *AuthManager) PasswordSet(ctx context.Context) (bool, error) {
	encodedHash, err := manager.store.LoadAdminPasswordHash(ctx)
	if err != nil {
		return false, err
	}
	return encodedHash != "", nil
}

// SetupPassword sets the initial admin password and returns a new session token.
// It fails with ErrPasswordAlreadySet once a password exists.
func (manager *AuthManager) SetupPassword(ctx context.Context, password string) (string, error) {
	if err := validatePassword(password); err != nil {
		return "", err
	}

	manager.setupMutex.Lock()
	defer manager.setupMutex.Unlock()

	existingHash, err := manager.store.LoadAdminPasswordHash(ctx)
	if err != nil {
		return "", err
	}
	if existingHash != "" {
		return "", ErrPasswordAlreadySet
	}

	encodedHash, err := hashPassword(password)
	if err != nil {
		return "", err
	}
	if err := manager.store.SaveAdminPasswordHash(ctx, encodedHash); err != nil {
		return "", err
	}
	return manager.createSession()
}

// Login verifies the password and returns a new session token.
func (manager *AuthManager) Login(ctx context.Context, password string) (string, error) {
	if password == "" {
		return "", ErrInvalidPassword
	}
	encodedHash, err := manager.store.LoadAdminPasswordHash(ctx)
	if err != nil {
		return "", err
	}
	if encodedHash == "" {
		return "", ErrPasswordNotSet
	}
	if !verifyPassword(password, encodedHash) {
		return "", ErrInvalidPassword
	}
	return manager.createSession()
}

// Authenticate reports whether token belongs to an active session.
func (manager *AuthManager) Authenticate(token string) bool {
	if token == "" {
		return false
	}
	manager.sessionMutex.Lock()
	defer manager.sessionMutex.Unlock()
	expiresAt, exists := manager.sessions[token]
	if !exists {
		return false
	}
	if !time.Now().Before(expiresAt) {
		delete(manager.sessions, token)
		return false
	}
	return true
}

// Logout invalidates a session token.
func (manager *AuthManager) Logout(token string) {
	if token == "" {
		return
	}
	manager.sessionMutex.Lock()
	delete(manager.sessions, token)
	manager.sessionMutex.Unlock()
}

func (manager *AuthManager) createSession() (string, error) {
	tokenBytes, err := randomBytes(32)
	if err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(tokenBytes)
	expiresAt := time.Now().Add(sessionLifetime)

	manager.sessionMutex.Lock()
	now := time.Now()
	for existingToken, existingExpiry := range manager.sessions {
		if !now.Before(existingExpiry) {
			delete(manager.sessions, existingToken)
		}
	}
	manager.sessions[token] = expiresAt
	manager.sessionMutex.Unlock()
	return token, nil
}

func validatePassword(password string) error {
	if strings.TrimSpace(password) == "" {
		return newValidationError("密码不能为空或全为空格")
	}
	passwordLength := utf8.RuneCountInString(password)
	if passwordLength < minimumPasswordLength {
		return newValidationError("密码至少需要 %d 个字符", minimumPasswordLength)
	}
	if passwordLength > maximumPasswordLength {
		return newValidationError("密码不能超过 %d 个字符", maximumPasswordLength)
	}
	return nil
}

func hashPassword(password string) (string, error) {
	salt, err := randomBytes(passwordSaltLength)
	if err != nil {
		return "", err
	}
	derivedKey, err := pbkdf2.Key(sha256.New, password, salt, passwordHashIterations, passwordKeyLength)
	if err != nil {
		return "", fmt.Errorf("生成密码哈希失败: %w", err)
	}
	encodedHash := fmt.Sprintf(
		"%s$%d$%s$%s",
		passwordHashAlgorithm,
		passwordHashIterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(derivedKey),
	)
	return encodedHash, nil
}

func verifyPassword(password, encodedHash string) bool {
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 4 || parts[0] != passwordHashAlgorithm {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations <= 0 || iterations > 5_000_000 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	expectedKey, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(expectedKey) == 0 {
		return false
	}
	derivedKey, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(expectedKey))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(derivedKey, expectedKey) == 1
}

type authPasswordRequest struct {
	Password string `json:"password"`
}

type authStatusResponse struct {
	OK            bool `json:"ok"`
	PasswordSet   bool `json:"password_set"`
	Authenticated bool `json:"authenticated"`
}

func sessionTokenFromRequest(request *http.Request) string {
	cookie, err := request.Cookie(sessionCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

func isSecureRequest(request *http.Request) bool {
	return request.TLS != nil || strings.EqualFold(request.Header.Get("X-Forwarded-Proto"), "https")
}

func setSessionCookie(writer http.ResponseWriter, request *http.Request, token string) {
	http.SetCookie(writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  time.Now().Add(sessionLifetime),
		MaxAge:   int(sessionLifetime / time.Second),
		HttpOnly: true,
		Secure:   isSecureRequest(request),
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookie(writer http.ResponseWriter, request *http.Request) {
	http.SetCookie(writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecureRequest(request),
		SameSite: http.SameSiteLaxMode,
	})
}

func (server *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if !server.service.authManager.Authenticate(sessionTokenFromRequest(request)) {
			writeError(writer, http.StatusUnauthorized, "未登录或登录已过期")
			return
		}
		next(writer, request)
	}
}

func (server *Server) handleAuthStatus(writer http.ResponseWriter, request *http.Request) {
	passwordSet, err := server.service.authManager.PasswordSet(request.Context())
	if err != nil {
		server.logger.Error("读取登录密码状态失败", "error", err)
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, authStatusResponse{
		OK:            true,
		PasswordSet:   passwordSet,
		Authenticated: server.service.authManager.Authenticate(sessionTokenFromRequest(request)),
	})
}

func (server *Server) handleAuthSetup(writer http.ResponseWriter, request *http.Request) {
	var input authPasswordRequest
	if err := decodeJSON(writer, request, &input, 16<<10); err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}

	sessionToken, err := server.service.authManager.SetupPassword(request.Context(), input.Password)
	if err != nil {
		var validationError *ValidationError
		switch {
		case errors.As(err, &validationError):
			writeError(writer, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrPasswordAlreadySet):
			writeError(writer, http.StatusConflict, err.Error())
		default:
			server.logger.Error("设置登录密码失败", "error", err)
			writeError(writer, http.StatusInternalServerError, "设置登录密码失败，请稍后重试")
		}
		return
	}
	setSessionCookie(writer, request, sessionToken)
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (server *Server) handleAuthLogin(writer http.ResponseWriter, request *http.Request) {
	var input authPasswordRequest
	if err := decodeJSON(writer, request, &input, 16<<10); err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}

	sessionToken, err := server.service.authManager.Login(request.Context(), input.Password)
	if err != nil {
		switch {
		case errors.Is(err, ErrPasswordNotSet):
			writeError(writer, http.StatusConflict, err.Error())
		case errors.Is(err, ErrInvalidPassword):
			writeError(writer, http.StatusUnauthorized, "密码错误")
		default:
			server.logger.Error("登录验证失败", "error", err)
			writeError(writer, http.StatusInternalServerError, "登录失败，请稍后重试")
		}
		return
	}
	setSessionCookie(writer, request, sessionToken)
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}

func (server *Server) handleAuthLogout(writer http.ResponseWriter, request *http.Request) {
	server.service.authManager.Logout(sessionTokenFromRequest(request))
	clearSessionCookie(writer, request)
	writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
}
