package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const (
	settingAPIKey          = "api_key"
	settingAdminPasswd     = "AdminPasswd"
	settingBotAppID        = "bot_app_id"
	settingBotAppSecret    = "bot_app_secret"
	settingBotName         = "bot_name"
	settingRecipientOpenID = "recipient_openid"
)

const messagesTableColumns = `(
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	title         TEXT    NOT NULL,
	content       TEXT    NOT NULL,
	status        TEXT    NOT NULL CHECK (status IN ('sent', 'failed')),
	qq_message_id TEXT    NOT NULL DEFAULT '',
	error         TEXT    NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	duration_ms   INTEGER NOT NULL DEFAULT 0
)`

const databaseSchema = `
CREATE TABLE IF NOT EXISTS settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS messages ` + messagesTableColumns + `;

CREATE INDEX IF NOT EXISTS idx_messages_created_at ON messages (created_at DESC, id DESC);
`

// BotConfig is the single QQ bot binding used by the gateway.
type BotConfig struct {
	AppID           string
	AppSecret       string
	BotName         string
	RecipientOpenID string
}

// Message is one row of the delivery log. Content is the rendered plain-text message sent to QQ.
type Message struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Content     string `json:"content"`
	Status      string `json:"status"`
	QQMessageID string `json:"qq_msg_id"`
	Error       string `json:"error"`
	CreatedAt   int64  `json:"created_at"`
	DurationMS  int64  `json:"duration_ms"`
}

// Store wraps the SQLite database.
type Store struct {
	database *sql.DB
}

// OpenStore opens (and creates if needed) the SQLite database at path.
func OpenStore(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("数据库路径不能为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}

	database, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}
	// A single connection keeps writes serialized and avoids SQLITE_BUSY.
	database.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA synchronous=NORMAL;",
	} {
		if _, err := database.ExecContext(ctx, pragma); err != nil {
			database.Close()
			return nil, fmt.Errorf("初始化数据库失败: %w", err)
		}
	}
	if _, err := database.ExecContext(ctx, databaseSchema); err != nil {
		database.Close()
		return nil, fmt.Errorf("初始化数据库表失败: %w", err)
	}
	if err := migrateLegacySchema(ctx, database); err != nil {
		database.Close()
		return nil, fmt.Errorf("升级数据库结构失败: %w", err)
	}
	_ = os.Chmod(path, 0o600)

	return &Store{database: database}, nil
}

// migrateLegacySchema upgrades databases created by earlier releases:
// target_openid -> recipient_openid, admin_password_hash -> AdminPasswd,
// markdown / message_text -> content, and old message columns.
func migrateLegacySchema(ctx context.Context, database *sql.DB) error {
	transaction, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer transaction.Rollback()

	if _, err := transaction.ExecContext(ctx,
		`UPDATE OR IGNORE settings SET key = ? WHERE key = ?`, settingRecipientOpenID, "target_openid"); err != nil {
		return err
	}
	if _, err := transaction.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, "target_openid"); err != nil {
		return err
	}
	if _, err := transaction.ExecContext(ctx,
		`UPDATE OR IGNORE settings SET key = ? WHERE key = ?`, settingAdminPasswd, "admin_password_hash"); err != nil {
		return err
	}
	if _, err := transaction.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, "admin_password_hash"); err != nil {
		return err
	}

	rows, err := transaction.QueryContext(ctx, `PRAGMA table_info(messages)`)
	if err != nil {
		return err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var columnID, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&columnID, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	switch {
	case !columns["title"] && columns["qq_msg_id"] && columns["markdown"]:
		// First-release schema: rebuild with title, content and qq_message_id.
		statements := []string{
			`ALTER TABLE messages RENAME TO messages_legacy`,
			`CREATE TABLE messages ` + messagesTableColumns,
			`INSERT INTO messages (id, title, content, status, qq_message_id, error, created_at, duration_ms)
			 SELECT id, '', markdown, status, qq_msg_id, error, created_at, duration_ms FROM messages_legacy`,
			`DROP TABLE messages_legacy`,
		}
		for _, statement := range statements {
			if _, err := transaction.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	case columns["markdown"] && !columns["content"]:
		// Markdown-release schema: only the column name changes.
		if _, err := transaction.ExecContext(ctx, `ALTER TABLE messages RENAME COLUMN markdown TO content`); err != nil {
			return err
		}
	case columns["message_text"] && !columns["content"]:
		// Plain-text-release schema: only the column name changes.
		if _, err := transaction.ExecContext(ctx, `ALTER TABLE messages RENAME COLUMN message_text TO content`); err != nil {
			return err
		}
	}

	if _, err := transaction.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_messages_created_at ON messages (created_at DESC, id DESC)`); err != nil {
		return err
	}
	return transaction.Commit()
}

// Close closes the underlying database.
func (store *Store) Close() error {
	return store.database.Close()
}

func (store *Store) getSetting(ctx context.Context, key string) (string, error) {
	var value string
	err := store.database.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("读取配置失败: %w", err)
	}
	return value, nil
}

func (store *Store) setSetting(ctx context.Context, key, value string) error {
	_, err := store.database.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("保存配置失败: %w", err)
	}
	return nil
}

// EnsureAPIKey returns the push API key, generating it on first use.
func (store *Store) EnsureAPIKey(ctx context.Context) (string, error) {
	existingKey, err := store.getSetting(ctx, settingAPIKey)
	if err != nil {
		return "", err
	}
	if existingKey != "" {
		return existingKey, nil
	}

	newKey, err := newAPIKey()
	if err != nil {
		return "", err
	}
	// INSERT OR IGNORE keeps the first key if two callers race.
	if _, err := store.database.ExecContext(ctx,
		`INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)`, settingAPIKey, newKey); err != nil {
		return "", fmt.Errorf("生成 API 令牌失败: %w", err)
	}
	return store.getSetting(ctx, settingAPIKey)
}

// RegenerateAPIKey replaces the push API key and returns the new one.
func (store *Store) RegenerateAPIKey(ctx context.Context) (string, error) {
	newKey, err := newAPIKey()
	if err != nil {
		return "", err
	}
	if err := store.setSetting(ctx, settingAPIKey, newKey); err != nil {
		return "", err
	}
	return newKey, nil
}

func randomBytes(byteCount int) ([]byte, error) {
	buffer := make([]byte, byteCount)
	if _, err := rand.Read(buffer); err != nil {
		return nil, fmt.Errorf("生成随机数据失败: %w", err)
	}
	return buffer, nil
}

func newAPIKey() (string, error) {
	buffer, err := randomBytes(32)
	if err != nil {
		return "", err
	}
	return "qpush_" + base64.RawURLEncoding.EncodeToString(buffer), nil
}

// LoadAdminPasswordHash returns the stored password hash, or an empty string if no password is set.
func (store *Store) LoadAdminPasswordHash(ctx context.Context) (string, error) {
	return store.getSetting(ctx, settingAdminPasswd)
}

// SaveAdminPasswordHash stores an encoded password hash.
func (store *Store) SaveAdminPasswordHash(ctx context.Context, encodedHash string) error {
	return store.setSetting(ctx, settingAdminPasswd, encodedHash)
}

// LoadBotConfig reads the bot configuration from settings.
func (store *Store) LoadBotConfig(ctx context.Context) (BotConfig, error) {
	rows, err := store.database.QueryContext(ctx,
		`SELECT key, value FROM settings WHERE key IN (?, ?, ?, ?)`,
		settingBotAppID, settingBotAppSecret, settingBotName, settingRecipientOpenID)
	if err != nil {
		return BotConfig{}, fmt.Errorf("读取机器人配置失败: %w", err)
	}
	defer rows.Close()

	var config BotConfig
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return BotConfig{}, fmt.Errorf("读取机器人配置失败: %w", err)
		}
		switch key {
		case settingBotAppID:
			config.AppID = value
		case settingBotAppSecret:
			config.AppSecret = value
		case settingBotName:
			config.BotName = value
		case settingRecipientOpenID:
			config.RecipientOpenID = value
		}
	}
	if err := rows.Err(); err != nil {
		return BotConfig{}, fmt.Errorf("读取机器人配置失败: %w", err)
	}
	return config, nil
}

// SaveBotConfig atomically writes the complete bot configuration.
func (store *Store) SaveBotConfig(ctx context.Context, config BotConfig) error {
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("保存机器人配置失败: %w", err)
	}
	defer transaction.Rollback()

	statement, err := transaction.PrepareContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`)
	if err != nil {
		return fmt.Errorf("保存机器人配置失败: %w", err)
	}
	defer statement.Close()

	for _, entry := range [][2]string{
		{settingBotAppID, config.AppID},
		{settingBotAppSecret, config.AppSecret},
		{settingBotName, config.BotName},
		{settingRecipientOpenID, config.RecipientOpenID},
	} {
		if _, err := statement.ExecContext(ctx, entry[0], entry[1]); err != nil {
			return fmt.Errorf("保存机器人配置失败: %w", err)
		}
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("保存机器人配置失败: %w", err)
	}
	return nil
}

// ClearBotConfig removes the bot credentials and recipient binding.
func (store *Store) ClearBotConfig(ctx context.Context) error {
	_, err := store.database.ExecContext(ctx,
		`DELETE FROM settings WHERE key IN (?, ?, ?, ?)`,
		settingBotAppID, settingBotAppSecret, settingBotName, settingRecipientOpenID)
	if err != nil {
		return fmt.Errorf("清除机器人配置失败: %w", err)
	}
	return nil
}

// AddMessage inserts a delivery log row and fills message.ID.
func (store *Store) AddMessage(ctx context.Context, message *Message) error {
	result, err := store.database.ExecContext(ctx,
		`INSERT INTO messages (title, content, status, qq_message_id, error, created_at, duration_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		message.Title, message.Content, message.Status, message.QQMessageID, message.Error, message.CreatedAt, message.DurationMS)
	if err != nil {
		return fmt.Errorf("写入发送记录失败: %w", err)
	}
	insertedID, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("写入发送记录失败: %w", err)
	}
	message.ID = insertedID
	return nil
}

// ListMessages returns messages newest first together with the total count.
func (store *Store) ListMessages(ctx context.Context, limit, offset int) ([]Message, int, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	var totalCount int
	if err := store.database.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&totalCount); err != nil {
		return nil, 0, fmt.Errorf("读取发送记录失败: %w", err)
	}

	rows, err := store.database.QueryContext(ctx,
		`SELECT id, title, content, status, qq_message_id, error, created_at, duration_ms
		 FROM messages ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("读取发送记录失败: %w", err)
	}
	defer rows.Close()

	messages := make([]Message, 0, limit)
	for rows.Next() {
		var message Message
		if err := rows.Scan(
			&message.ID, &message.Title, &message.Content, &message.Status,
			&message.QQMessageID, &message.Error, &message.CreatedAt, &message.DurationMS,
		); err != nil {
			return nil, 0, fmt.Errorf("读取发送记录失败: %w", err)
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("读取发送记录失败: %w", err)
	}
	return messages, totalCount, nil
}

// DeleteMessage deletes one delivery log row. It reports whether a row existed.
func (store *Store) DeleteMessage(ctx context.Context, messageID int64) (bool, error) {
	result, err := store.database.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, messageID)
	if err != nil {
		return false, fmt.Errorf("删除发送记录失败: %w", err)
	}
	deletedRows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("删除发送记录失败: %w", err)
	}
	return deletedRows > 0, nil
}

// ClearMessages deletes all delivery log rows and returns how many were removed.
func (store *Store) ClearMessages(ctx context.Context) (int64, error) {
	result, err := store.database.ExecContext(ctx, `DELETE FROM messages`)
	if err != nil {
		return 0, fmt.Errorf("清空发送记录失败: %w", err)
	}
	deletedRows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("清空发送记录失败: %w", err)
	}
	return deletedRows, nil
}

// LastMessage returns the newest delivery log row, or nil when the log is empty.
func (store *Store) LastMessage(ctx context.Context) (*Message, error) {
	var message Message
	err := store.database.QueryRowContext(ctx,
		`SELECT id, title, content, status, qq_message_id, error, created_at, duration_ms
		 FROM messages ORDER BY created_at DESC, id DESC LIMIT 1`).
		Scan(
			&message.ID, &message.Title, &message.Content, &message.Status,
			&message.QQMessageID, &message.Error, &message.CreatedAt, &message.DurationMS,
		)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取最近发送记录失败: %w", err)
	}
	return &message, nil
}
