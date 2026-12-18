# qpush

**简单调用接口即可给自己发送通知。**

[![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)
[![QQ Bot](https://img.shields.io/badge/QQ%20Bot-API%20v2-12B7F5)](https://bot.q.qq.com/wiki/)
[![SQLite](https://img.shields.io/badge/Database-SQLite-003B57?logo=sqlite&logoColor=white)](https://www.sqlite.org/)

qpush 是一个单用户、单机器人的 QQ 消息推送网关：自动化任务向 `POST /notific` 发送一条 JSON（`title` + `body`），qpush 把内容排版成纯文本，通过 QQ 机器人以 `msg_type=0` 的文本消息发送到你绑定的 QQ 会话。

```text
自动化任务 ──POST /notific──▶ qpush ──msg_type=0──▶ QQ 机器人 ──▶ 你的 QQ
```

## 功能特性

- **极简推送接口**：请求体只有 `title` 和 `body` 两个字段
- **纯文本排版**：标题用 `【】` 包裹、正文紧接其下、分割线 + 北京时间时间戳收尾，全部通过 `msg_type=0` + 顶层 `content` 发送
- **两种接入方式**：QQ 扫码接入（打开页面自动生成 150px 二维码）或手动填写 AppID / AppSecret
- **完整的接收人绑定**：手动接入后给机器人发任意一条消息，qpush 通过 WebSocket 自动记录 OpenID 并被动回复确认
- **四步管理页面**：接入机器人 → 推送 API 示例 → 发送记录（支持单条删除、清空全部）→ 健康检测
- **网页登录保护**：首次访问设置密码（6–128 个字符），之后使用会话 Cookie 登录；管理接口全部受保护
- **健康检测**：检查 QQ 凭据、接收人绑定、WebSocket 长连接，并可发送真实测试消息
- **SQLite 持久化**：两张表（`settings`、`messages`），纯 Go 驱动，无需 CGO / gcc
- **单文件部署**：网页资源通过 `embed` 打进二进制，运行只需要一个可执行文件和数据目录
- **HTTPS 支持**：提供证书和私钥即可直接以 HTTPS（TLS 1.2+）启动，也兼容反向代理
- **运行参数**：`-addr` / `-data` / `-cert` / `-key` 四个命令行参数
- **开源友好**：标准 `go.mod`、MIT License，克隆仓库即可 `go build`

## 快速开始

### 环境要求

- Go 1.26 或更高版本（仅编译时需要；运行只需编译后的二进制）
- 一个 QQ 机器人（可在 [QQ 开放平台](https://q.qq.com/) 创建）

### 编译并运行

```bash
git clone <你的仓库地址> qpush
cd qpush
go mod download
go build -o qpush .
./qpush
```

看到日志 `qpush 已启动` 后，打开 <http://127.0.0.1:8080>。

Windows 下编译命令为：

```powershell
go build -o qpush.exe .
.\qpush.exe
```

### 运行参数

如果使用容器平台或管理面板部署，请把下面的参数填到「启动命令 / 参数（Args）」中，而不是「环境变量」中。

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-addr` | `127.0.0.1:8080` | 监听地址；提供 cert 和 key 时该端口直接启用 HTTPS |
| `-data` | `./data` | 数据目录 |
| `-cert` | 空 | HTTPS 证书 PEM 文件 |
| `-key` | 空 | HTTPS 私钥 PEM 文件 |
| `-h` / `-help` | — | 显示帮助 |

示例：

```bash
# 默认本机 HTTP 监听
./qpush

# 对外监听并指定数据目录
./qpush -addr 0.0.0.0:8080 -data /var/lib/qpush
```

数据库文件位于 `-data` 目录下的 `qpush.db`，默认即 `./data/qpush.db`。

QQ 接口地址固定写在源码中，不提供运行参数或环境变量：

- REST API：`https://api.sgroup.qq.com`
- 访问令牌：`https://bots.qq.com/app/getAppAccessToken`
- 扫码绑定：`https://q.qq.com`

### 启用 HTTPS

同时提供证书和私钥即可让监听端口直接使用 HTTPS（最低 TLS 1.2），不需要额外的反向代理：

```bash
./qpush -addr 0.0.0.0:8443 -cert /etc/qpush/cert.pem -key /etc/qpush/key.pem
```

启动日志会显示 `scheme=https`，之后访问 `https://<服务器地址>:8443`。HTTPS 模式下会自动：

- 为登录会话 Cookie 添加 `Secure` 属性
- 返回 `Strict-Transport-Security` 响应头
- 使用 TLS 1.2 及以上协议

`cert` 和 `key` 必须同时提供，否则启动时会提示 `HTTPS 需要同时提供 cert 和 key` 并退出。

测试时可以生成自签名证书（浏览器会提示不受信任）：

```bash
openssl req -x509 -newkey rsa:2048 -nodes \
  -keyout key.pem -out cert.pem -days 365 \
  -subj "/CN=qpush.local"
./qpush -addr 0.0.0.0:8443 -cert cert.pem -key key.pem
```

正式对外使用请换用受信任的证书（如 Let's Encrypt），或把 qpush 放在 Caddy / Nginx 等 HTTPS 反向代理之后。私钥文件请放在仓库目录之外，`.gitignore` 已忽略 `*.pem`、`*.key`、`*.crt`。

## 首次使用

1. **设置登录密码**：首次打开网页会要求设置管理密码（6–128 个字符，不能全为空格）。
2. **接入 QQ 机器人**：在第一步选择扫码接入或手动填写凭据。
3. **复制推送示例**：在第二步复制访问令牌和 cURL / Python / Node.js 示例。
4. **发送测试消息**：在第四步点击「发送测试消息」，确认 QQ 收到消息。

数据库默认保存在 `./data/qpush.db`（目录权限 `0700`，数据库文件权限 `0600`）。

## 接入 QQ 机器人

### 方式一：QQ 扫码接入（推荐）

1. 登录后进入第一步，页面会**自动请求并显示二维码**，无需点击生成。
2. 用手机 QQ 扫描二维码，按 `q.qq.com` 页面提示添加机器人并完成授权。
3. 扫码成功后自动完成接入，AppSecret 由 qpush 在本地解密并保存。

实现说明：

- 调用 `q.qq.com` 的 `POST /lite/create_bind_task` 创建绑定任务，本地生成随机 256 位 AES 密钥并通过 `key` 字段传给平台。
- 二维码内容为 `https://q.qq.com/qqbot/openclaw/connect.html?task_id=<task_id>&_wv=2`，与腾讯官方 OpenClaw QQ 机器人 CLI 一致。
- 每 2 秒轮询 `POST /lite/poll_bind_result`。扫码完成后平台返回 `bot_appid`、`bot_encrypt_secret`、`user_openid`，qpush 使用本地 AES 密钥按 **AES-256-GCM**（`IV(12 字节) || 密文 || Tag(16 字节)`）解密 AppSecret 并保存凭据和接收人。
- 二维码容器为响应式正方形（`width: 100%; max-width: 150px; aspect-ratio: 1 / 1`），过期后可点击「刷新二维码」重新生成；解绑后会自动生成新的二维码。

> `/lite/*` 接口和 `connect.html` 页面是 QQ 开放平台目前提供给 OpenClaw / Hermes 等客户端的扫码接入通道，并非公开承诺长期不变的 API。若平台调整导致扫码不可用，请使用手动方式。

### 方式二：手动填写 AppID 和 AppSecret

1. 打开 [q.qq.com](https://q.qq.com/) 创建机器人，在开发设置中复制 **AppID** 和 **AppSecret**（AppSecret 通常只展示一次）。
2. 在第一步填写并点击「保存并验证」，qpush 会调用 `getAppAccessToken` 校验凭据，通过后保存并连接 WebSocket。
3. 页面提示「等待绑定接收人」时，打开手机 QQ 向机器人发送任意一条消息（例如「绑定」）。
4. qpush 收到 `C2C_MESSAGE_CREATE` 事件后记录 `author.user_openid` 作为接收人，并被动回复一条确认消息，页面自动刷新为「已接入」。

补充说明：

- QQ 的 OpenID 按机器人隔离，更换 AppID 时会清空旧接收人；同一个 AppID 重新保存密钥时保留接收人。
- 「重新绑定接收人」只清除 OpenID，下一位给机器人发消息的人会被绑定为接收人。
- 「解绑并重新接入」会清除凭据和接收人，但保留历史发送记录。
- 一旦绑定接收人，其他 QQ 用户给机器人发消息不会覆盖绑定，也不会收到回复。

## 推送 API

- **地址**：`POST http://127.0.0.1:8080/notific`
- **请求头**：
  - `Authorization: Bearer <访问令牌>`（也兼容 `X-API-Key: <访问令牌>`）
  - `Content-Type: application/json`
- **访问令牌**：在网页第二步获取或重置，形如 `qpush_...`，与网页登录密码相互独立

### 请求字段

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `title` | string | 是 | 消息标题，纯文本 |
| `body` | string | 否 | 消息正文，纯文本，支持换行 |

请求体只接受这两个字段，`content`、`level`、`fields`、`markdown` 等旧字段都会作为未知字段返回 400。

### 请求示例

```bash
export QPUSH_TOKEN="qpush_在网页第二步复制的令牌"

curl -X POST "http://127.0.0.1:8080/notific" \
  -H "Authorization: Bearer ${QPUSH_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
  "title": "构建完成",
  "body": "项目 demo-app 已构建成功，耗时 42 秒。"
}'
```

Python：

```python
import requests

response = requests.post(
    "http://127.0.0.1:8080/notific",
    headers={"Authorization": "Bearer qpush_你的令牌"},
    json={
        "title": "构建完成",
        "body": "项目 demo-app 已构建成功，耗时 42 秒。",
    },
    timeout=20,
)
print(response.status_code, response.text)
```

Node.js（18+）：

```javascript
fetch("http://127.0.0.1:8080/notific", {
  method: "POST",
  headers: {
    "Authorization": "Bearer qpush_你的令牌",
    "Content-Type": "application/json",
  },
  body: JSON.stringify({
    title: "构建完成",
    body: "项目 demo-app 已构建成功，耗时 42 秒。",
  }),
})
  .then(async (response) => console.log(response.status, await response.text()))
  .catch(console.error);
```

### 消息排版

qpush 会把 `title` 和 `body` 排版成如下纯文本消息，各段之间**不留空行**，末尾是分割线和时间戳：

```text
【构建完成】
项目 demo-app 已构建成功，耗时 42 秒。
──────────────
2026-12-18 16:30:00
```

排版规则：

- `title` 去掉首尾空白并把连续空白合并为一个空格，放在首行并用 `【】` 包裹。
- `body` 统一换行符、去掉行尾空白和首尾空行，保留正文自身的段落换行，紧接在标题下一行。
- 随后直接换行显示分割线 `──────────────`，最后一行是时间戳 `YYYY-MM-DD HH:mm:ss`（固定北京时间 UTC+8）。
- 只有标题时，标题下一行直接是分割线和时间戳。
- 生成后的纯文本总长度（含分割线和时间戳）不能超过 **4000 个字符**，超出返回 400。
- QQ 文本消息无法设置字号，时间戳以独立最后一行展示。

### 响应

成功响应（HTTP 200）：

```json
{
  "ok": true,
  "id": 12,
  "status": "sent",
  "qq_msg_id": "ROBOT1.0_xxxxxxxx",
  "duration_ms": 86
}
```

| HTTP | 含义 |
| --- | --- |
| `200` | 已推送到 QQ 接口；`id` 为发送记录编号，`qq_msg_id` 为 QQ 返回的消息 ID |
| `400` | 请求体不是合法 JSON、包含未知字段、`title` 为空，或排版后超过 4000 字符 |
| `401` | 推送访问令牌缺失或无效 |
| `409` | 尚未接入机器人，或尚未绑定接收人 |
| `502` | QQ 接口发送失败；原因写入发送记录，响应包含失败的记录 `id` |

- qpush 收到请求后会在服务端完成发送和记录，即使调用方提前断开连接也会继续完成；建议调用方超时设为 20–25 秒。
- **不会自动重试**，避免重复推送。QQ 明确返回错误时可修复后重发；网络超时等不确定结果请先查看发送记录和 QQ 会话。
- 令牌重置后旧令牌立即失效，请勿提交到代码仓库或发给不可信的人。

### 发送给 QQ 的请求

qpush 使用 QQ Bot API v2 的单聊纯文本消息（`msg_type=0`）：

```http
POST https://api.sgroup.qq.com/v2/users/{user_openid}/messages
Authorization: QQBot <access_token>
Content-Type: application/json

{
  "content": "【构建完成】\n项目 demo-app 已构建成功，耗时 42 秒。\n──────────────\n2026-12-18 16:30:00",
  "msg_type": 0
}
```

- 自动化推送是主动消息，不带 `msg_id`。
- 绑定确认是被动回复，同样使用 `msg_type=0` 和顶层 `content`，并额外携带收到的 `msg_id` 与 `msg_seq: 1`。

### QQ 主动消息限制

主动消息权限由 QQ 开放平台控制。若返回以下错误，请按 [QQ 开放平台](https://q.qq.com/) 当前规则处理（发布机器人、开启主动消息能力、确认好友关系等），原始错误会记录在发送记录中：

| 错误码 | 含义 |
| --- | --- |
| `40034105` | 无主动消息权限 |
| `40054013` | 用户拒收消息 |
| `40054004` | 无好友关系 |

## 网页功能

| 步骤 | 功能 |
| --- | --- |
| 第一步 · 接入机器人 | 自动生成 150px 扫码二维码；或手动填写 AppID / AppSecret；显示已绑定机器人、接收人和 WebSocket 状态；支持重新绑定接收人、解绑 |
| 第二步 · 推送 API 示例 | 显示 `/notific` 地址、访问令牌（显示 / 复制 / 重置）、cURL / Python / Node.js 示例和实际排版预览 |
| 第三步 · 发送记录 | 分页展示发送时间、状态、标题、QQ 消息 ID、耗时；可展开查看完整发送内容和错误原因；支持删除单条记录或清空全部记录 |
| 第四步 · 健康检测 | 检查网关服务、QQ 凭据、接收人绑定、WebSocket 长连接；支持重新检测和发送真实测试消息 |

WebSocket 长连接使用 QQ 官方网关：`GET /gateway` 获取地址，`op=2 IDENTIFY`（intents `1 << 25`），按 HELLO 心跳间隔发送心跳，断线后按 `2s / 5s / 10s / 30s / 60s` 退避并使用 `op=6 RESUME` 恢复会话。长连接主要用于接收消息和绑定接收人，推送本身走 REST API。

## 安全说明

- **登录密码**：使用 PBKDF2-HMAC-SHA256（60 万次迭代、16 字节随机盐）存储为 `pbkdf2-sha256$迭代次数$盐$哈希`，数据库中无明文密码。
- **密码要求**：6–128 个字符，不能全为空格。
- **会话**：`qpush_session` Cookie，`HttpOnly`、`SameSite=Lax`、`Path=/`，有效期 7 天；会话保存在内存中，重启服务后需要重新登录；直接 HTTPS 或 `X-Forwarded-Proto: https` 时自动带 `Secure`。
- **受保护范围**：除 `/`、`/assets/*`、`/healthz`、`/api/auth/*` 和 `/notific` 外，所有 `/api/*` 管理接口都需要登录会话。
- **推送令牌**：`/notific` 使用独立的 Bearer 令牌，不依赖网页登录。
- **默认监听 `127.0.0.1:8080`**：管理页面没有额外账号体系。需要公网访问时，请用 `-cert`/`-key` 直接启用 HTTPS，或在 HTTPS 反向代理（Nginx、Caddy、Tailscale 等）之后暴露，并妥善保管推送令牌。

### 忘记密码

停止服务后删除密码字段，再启动并重新设置密码（不影响机器人配置、推送令牌和发送记录）：

```bash
sqlite3 data/qpush.db "DELETE FROM settings WHERE key='AdminPasswd';"
./qpush
```

## 数据库

SQLite 文件：`-data` 目录下的 `qpush.db`（默认 `./data/qpush.db`），启用 WAL 模式。

```sql
CREATE TABLE settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE messages (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    title         TEXT    NOT NULL,          -- 消息标题
    content       TEXT    NOT NULL,          -- 实际发送给 QQ 的纯文本
    status        TEXT    NOT NULL CHECK (status IN ('sent', 'failed')),
    qq_message_id TEXT    NOT NULL DEFAULT '',
    error         TEXT    NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,          -- Unix 毫秒时间戳
    duration_ms   INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX idx_messages_created_at ON messages (created_at DESC, id DESC);
```

`settings` 中的键：

| key | 说明 |
| --- | --- |
| `api_key` | 推送 API 的 Bearer 令牌，首次启动自动生成 |
| `AdminPasswd` | 网页登录密码的 PBKDF2 哈希（首次打开网页时设置） |
| `bot_app_id` | QQ 机器人 AppID |
| `bot_app_secret` | QQ 机器人 AppSecret（仅保存在本机数据库，不会返回给网页） |
| `bot_name` | 从 WebSocket READY 事件获取的机器人名称 |
| `recipient_openid` | 绑定的接收人 OpenID |

发送记录不自动清理，前端按浏览器本地时区展示时间。

旧版本数据库启动时自动迁移：

- `admin_password_hash` → `AdminPasswd`
- `target_openid` → `recipient_openid`
- `markdown` / `message_text` → `content`
- 更早的 `qq_msg_id` → `qq_message_id`，并补充 `title` 列

## 项目结构

```text
qpush/
├── go.mod                  Go 模块与依赖
├── go.sum                  依赖校验和
├── main.go                 程序入口、运行参数解析、HTTP/HTTPS 服务与优雅退出
├── store.go                SQLite 存储（settings / messages）与旧结构迁移
├── auth.go                 登录密码哈希、会话管理、登录/登出处理
├── push.go                 推送入参校验与纯文本排版（含 UTC+8 时间戳）
├── qqclient.go             QQ 访问令牌缓存、/gateway、发送 msg_type=0 纯文本消息
├── onboard.go              扫码绑定、AES-256-GCM 解密、二维码生成与轮询
├── bot.go                  QQ WebSocket 长连接、心跳、重连/恢复、C2C 事件
├── service.go              接入、推送、绑定、健康检测等业务逻辑
├── server.go               HTTP 路由、登录鉴权、CSP 等安全响应头
├── web.go                  内嵌 web/ 静态资源（embed）
├── web/
│   ├── index.html          登录页 + 四步单页界面
│   ├── app.css             样式（响应式二维码、登录页、管理界面）
│   └── app.js              前端交互
├── README.md               项目说明
├── LICENSE                 MIT License
└── .gitignore              忽略编译产物、本地数据和证书
```

## 开发

```bash
# 下载依赖
go mod download

# 格式化与静态检查
gofmt -w .
go vet ./...

# 编译
go build -o qpush .
```

主要依赖：

| 依赖 | 用途 |
| --- | --- |
| [github.com/gorilla/websocket](https://github.com/gorilla/websocket) | QQ Bot WebSocket 长连接 |
| [github.com/skip2/go-qrcode](https://github.com/skip2/go-qrcode) | 本地生成扫码绑定二维码 |
| [modernc.org/sqlite](https://gitlab.com/cznic/sqlite) | 纯 Go SQLite 驱动，无需 CGO |

## 常见问题

**扫码后二维码过期或无法加载？**
点击「刷新二维码」重新创建绑定任务；若平台扫码通道不可用，改用手动填写 AppID / AppSecret。

**推送返回 409？**
说明尚未接入机器人或尚未绑定接收人。先完成第一步；手动接入后记得在手机 QQ 给机器人发送任意一条消息。

**推送返回 502 和 QQ 错误码？**
查看第三步发送记录里的原始错误。常见为 `40034105`（无主动消息权限）、`40054013`（用户拒收）、`40054004`（无好友关系）。

**时间戳为什么是 UTC+8？**
时间戳固定按北京时间输出，不受服务器所在时区影响。

**修改端口、数据目录或启用 HTTPS？**
使用运行参数，例如：

```bash
./qpush -addr 0.0.0.0:9000 -data /var/lib/qpush
./qpush -addr 0.0.0.0:8443 -cert /etc/qpush/cert.pem -key /etc/qpush/key.pem
```

查看全部参数：`./qpush -h`。

**启动 HTTPS 失败？**
确认 `cert` 和 `key` 同时提供、证书与私钥匹配且文件可读。自签名证书需要浏览器手动信任，公网使用建议换成受信任证书。

**健康检测里 WebSocket 显示重连中？**
推送走 REST API，长连接主要用于接收消息和绑定接收人；但健康检测仍会把长连接未建立标为异常。检查网络、机器人凭据和平台机器人状态即可，qpush 会自动重连。

## 已知限制

- 仅支持单机器人、单接收人、单聊（C2C）；不支持群聊、频道、多用户、多机器人路由。
- 登录会话保存在内存中，重启服务后需要重新登录；网页暂不提供修改密码入口，忘记密码按上面的 SQLite 方式重置。
- 扫码绑定依赖 QQ 开放平台提供给 OpenClaw / Hermes 的接口与页面，平台调整时可能失效，此时请使用手动方式。
- 不自动重试推送，不自动清理发送记录。
- 单端口模式：提供 `cert` 和 `key` 后 `-addr` 端口只提供 HTTPS，不再同时监听 HTTP；如需同时提供 HTTP 和 HTTPS，请在前面加反向代理。
- 纯文本消息无法设置字号；时间戳以独立最后一行展示。
- QQ 主动消息权限和配额由 QQ 开放平台决定，请以平台当前规则为准。

## 参考

- [QQ 开放平台](https://q.qq.com/)
- [QQ Bot API v2：发送单聊消息](https://bot.q.qq.com/wiki/develop/api-v2/autogen/api/v2_users_user_openid_messages.post.html)
- [tencent-connect/openclaw-qqbot](https://github.com/tencent-connect/openclaw-qqbot)
- [NousResearch/hermes-agent PR #11831](https://github.com/NousResearch/hermes-agent/pull/11831)

## License

本项目基于 [MIT License](LICENSE) 开源。

> 本项目为个人非官方项目，与腾讯 QQ 开放平台无隶属关系；使用 QQ 机器人相关接口时请遵守 QQ 开放平台的规则与协议。
