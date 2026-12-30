# SwitchAI API 文档

## 项目概述

SwitchAI 是一个 API 代理网关，支持：
- 多密钥管理
- AI API 格式转换（OpenAI ↔ Anthropic/Claude）
- 请求统计与历史记录
- 2FA 安全认证

## 代理转发 API

客户端请求通过 `/v1/*` 路径，由网关转发至配置的外部提供商。

### 认证

```http
Authorization: Bearer <server_key>
```

### 端点

#### 查询模型能力

```http
GET /v1/models
Authorization: Bearer <server_key>
```

仍按当前密钥列出模型别名。带 `anthropic-version` 的客户端获得 Anthropic 列表结构，其他客户端获得 OpenAI 列表结构。每个 `data[]` 条目可附带下列字段，未设置的字段会省略。

| 字段 | 含义 |
| --- | --- |
| `input_modalities` | 输入类型，可选 `text`、`image`、`audio`、`video`、`file` |
| `output_modalities` | 输出类型，可选 `text`、`image`、`audio`、`video` |
| `context_window` | 主模型上下文总窗口，单位为 Token |
| `max_input_tokens` | 主模型最大输入 Token 数 |
| `max_output_tokens` | 主模型最大输出 Token 数 |

主模型声明了某组类型时，别名查询会合并同组中已启用且协议兼容的备用模型声明，并考虑图片直达设置。列表不显示上游名称和密钥。临时限流、余额和接口实际支持情况仍可能影响请求。管理页为没有明确窗口信息的新模型预填 256K（262,144 Token）。最大输入和最大输出独立设置，留空时省略对应字段，不从总窗口推算。三项 Token 值只用于展示和查询，网关不会据此截断、拒绝或改写请求。

#### Chat Completions (OpenAI 格式)

```http
POST /v1/chat/completions
Content-Type: application/json

{
  "model": "claude-3-5-sonnet-20241022",
  "messages": [
    {"role": "user", "content": "Hello"}
  ],
  "max_tokens": 1024,
  "stream": false
}
```

#### Responses (OpenAI 格式)

```http
POST /v1/responses
Content-Type: application/json

{
  "model": "模型别名",
  "input": "Hello",
  "max_output_tokens": 128,
  "stream": false
}
```

用服务器密钥下的模型别名替换示例值。Anthropic 兼容模式会将请求转到 `/v1/messages`，沿用供应商的 Bearer 鉴权，客户端仍收到 Responses 格式的结果。图片可通过 `input_image` 传入 Base64 数据 URL 或图片链接。使用 `previous_response_id`、托管工具或文件 ID 时需配置能保留这些字段的原生 Responses 目标。

Codex 可在 `input` 中通过 `additional_tools` 传入工具定义，使用 `custom_tool_call` 和 `custom_tool_call_output` 传回自定义工具历史。工具结果可包含文本和图片。转 Chat 或 Messages 时，网关只会跳过 Codex 在 `tool_choice: "auto"` 下附带的 `{"type":"web_search","external_web_access":false}`，并在响应头 `X-SwitchAI-Skipped-Tools` 中返回 `web_search`。原生 Responses 目标会收到完整声明。

#### Messages (Anthropic/Claude 格式)

```http
POST /v1/messages
Content-Type: application/json
anthropic-version: 2023-06-01

{
  "model": "claude-3-5-sonnet-20241022",
  "messages": [
    {"role": "user", "content": "Hello"}
  ],
  "max_tokens": 1024
}
```

### 响应格式

流式响应返回 SSE 格式：

```http
data: {"id":"...","type":"content_block_delta","delta":{"type":"text_delta","text":"Hello"},"usage":{...}}

data: {"id":"...","type":"message_stop","usage":{"input_tokens":10,"output_tokens":20}}
```

## 管理后台 API

基础路径：`/api`

### 认证

除以下端点外，所有 API 均需登录认证：
- `POST /api/login`
- `POST /api/totp/setup`
- `POST /api/totp/verify`
- `GET /api/totp/status`

登录后通过 Cookie (`switchai_auth`) 维持会话。

---

### 2FA 管理

#### 获取 TOTP 状态

```http
GET /api/totp/status
```

响应：
```json
{
  "enabled": true,
  "has_secret": true
}
```

#### 设置 TOTP（首次）

```http
POST /api/totp/setup
```

响应：
```json
{
  "secret": "JBSWY3DPEHPK3PXP",
  "otpauth": "otpauth://totp/SwitchAI:admin?secret=...&issuer=SwitchAI"
}
```

#### 验证 TOTP 并启用

```http
POST /api/totp/verify
Content-Type: application/json

{
  "code": "123456"
}
```

响应（成功后自动登录）：
```json
{
  "message": "2FA绑定成功"
}
```

#### 登录

```http
POST /api/login
Content-Type: application/json

{
  "code": "123456"
}
```

#### 退出登录

```http
POST /api/logout
```

---

### 服务器密钥管理

#### 获取所有密钥

```http
GET /api/server-keys
```

响应：
```json
{
  "server_keys": [
    {
      "id": "uuid",
      "key": "sk-xxxxxxxxxxxx",
      "remark": "备注",
      "is_enabled": true,
      "created_at": "2024-01-01T00:00:00Z",
      "daily_req_limit": 1000,
      "total_req_limit": 0,
      "daily_cost_limit": 10.0,
      "total_cost_limit": 0
    }
  ]
}
```

#### 生成新密钥

```http
POST /api/server-keys/generate
```

响应：
```json
{
  "server_key": "sk-xxxxxxxxxxxx",
  "message": "密钥已生成"
}
```

#### 添加密钥

```http
POST /api/server-keys
Content-Type: application/json

{
  "remark": "备注",
  "daily_req_limit": 1000,
  "total_req_limit": 0,
  "daily_cost_limit": 10.0,
  "total_cost_limit": 0
}
```

#### 更新密钥

```http
PUT /api/server-keys/:id
Content-Type: application/json

{
  "remark": "新备注",
  "is_enabled": true,
  "daily_req_limit": 2000,
  "daily_cost_limit": 20.0
}
```

#### 删除密钥

```http
DELETE /api/server-keys/:id
```

#### 获取密钥统计

```http
GET /api/server-keys/:id/stats
```

响应：
```json
{
  "key_id": "uuid",
  "input_tokens": 1000,
  "output_tokens": 2000,
  "total_tokens": 3000,
  "ip_addresses": ["192.168.1.1"],
  "request_count": 50
}
```

#### 测试密钥

```http
POST /api/server-keys/:id/test
Content-Type: application/json

{
  "provider_type": "openai"
}
```

响应：
```json
{
  "success": true,
  "status": 200,
  "aiReply": "Hi!",
  "providerName": "MiniMax"
}
```

---

### 提供商管理

#### 获取所有提供商

```http
GET /api/providers
```

响应：
```json
{
  "providers": [
    {
      "id": "uuid",
      "name": "MiniMax",
      "base_url": "https://api.minimaxi.com",
      "api_key": "",
      "model": "abab6.5s-chat",
      "is_active": true,
      "is_openai_format": false
    }
  ],
  "active_provider": "uuid"
}
```

#### 添加提供商

```http
POST /api/providers
Content-Type: application/json

{
  "name": "MiniMax",
  "base_url": "https://api.minimaxi.com",
  "api_key": "your-api-key",
  "model": "abab6.5s-chat",
  "is_openai_format": false
}
```

#### 更新提供商

```http
PUT /api/providers/:id
Content-Type: application/json

{
  "name": "MiniMax",
  "base_url": "https://api.minimaxi.com",
  "api_key": "new-api-key",
  "model": "abab6.5s-chat",
  "is_active": true,
  "is_openai_format": false
}
```

#### 为同一提供商的不同模型配置能力

在添加或更新提供商的 JSON 中使用 `capabilities.models`，键是上游实际模型名。示例中两个模型都能接受文本，只有第二个声明了图片输入。

```json
{
  "capabilities": {
    "models": {
      "text-lite": {
        "input_modalities": ["text"],
        "output_modalities": ["text"],
        "context_window": 1048576,
        "max_input_tokens": 128000,
        "max_output_tokens": 32768
      },
      "vision-pro": {
        "input_modalities": ["text", "image"],
        "output_modalities": ["text"]
      }
    }
  }
}
```

提交 `models` 会替换该提供商的模型能力表，传入 `{}` 可清空。省略 `models` 时保留原表。每个模型可单独设置 `no_tools`、`no_stream` 和 `text_only`。前两项为真时分别跳过带工具和流式请求，最后一项兼容旧版跳过含图请求的行为。管理页使用 `input_modalities` 和 `output_modalities` 指定允许的类型。旧版提供商级开关仅用于兼容历史配置，新界面保存时会转换成各个模型的设置。每组类型留空表示不添加该组限制。声明后，输入内容或请求的输出类型不匹配时会按映射顺序寻找备用模型。没有显式请求输出类型时按文本处理。勾选类型不会新增上游协议本身缺少的媒体编解码功能。

#### 删除提供商

```http
DELETE /api/providers/:id
```

#### 激活提供商

```http
POST /api/providers/:id/activate
```

#### 测试提供商连接

```http
POST /api/providers/:id/test
```

响应：
```json
{
  "success": true,
  "status": 200,
  "message": "Connection successful",
  "response": "...",
  "aiReply": "Hi!"
}
```

---

### 统计信息

#### 获取总体统计

```http
GET /api/stats
```

响应：
```json
{
  "total_requests": 1000,
  "total_input_tokens": 50000,
  "total_output_tokens": 100000,
  "total_cost": 1.5,
  "active_clients": 5
}
```

#### 获取每日统计

```http
GET /api/stats/daily
```

响应：
```json
{
  "today": {
    "requests": 100,
    "input_tokens": 5000,
    "output_tokens": 10000,
    "cost": 0.15
  },
  "daily_history": [
    {
      "date": "2024-01-01",
      "requests": 100,
      "input_tokens": 5000,
      "output_tokens": 10000,
      "cost": 0.15
    }
  ]
}
```

#### 重置所有统计

```http
POST /api/stats/reset
```

#### 重置提供商统计

```http
POST /api/stats/reset/:provider_id
```

---

### 请求历史

#### 获取历史记录

```http
GET /api/history?page=1&page_size=20
```

响应：
```json
{
  "records": [
    {
      "id": "uuid",
      "timestamp": "2024-01-01T00:00:00Z",
      "method": "POST",
      "path": "/v1/messages",
      "client_ip": "192.168.1.1",
      "provider": "MiniMax",
      "model": "abab6.5s-chat",
      "status_code": 200,
      "duration": 1500,
      "input_tokens": 100,
      "output_tokens": 200,
      "cost": 0.003
    }
  ],
  "total": 100,
  "page": 1,
  "page_size": 20
}
```

#### 获取历史详情

```http
GET /api/history/:id
```

---

### WebSocket

#### 实时统计

```http
GET /api/ws
```

服务器主动推送统计数据更新。

#### 实时历史

```http
GET /api/ws/history
```

服务器主动推送新的请求记录。

---

## 外部 API 提供商配置

项目本身不硬编码外部 API 地址，而是通过管理后台配置提供商。常见的提供商配置示例：

### MiniMax

| 字段 | 值 |
|------|-----|
| Base URL | `https://api.minimaxi.com` |
| API Key | 您的 MiniMax API Key |
| 模型 | `abab6.5s-chat` |
| 格式 | Anthropic/Claude |

### Anthropic

| 字段 | 值 |
|------|-----|
| Base URL | `https://api.anthropic.com` |
| API Key | 您的 Anthropic API Key |
| 模型 | `claude-3-5-sonnet-20241022` |
| 格式 | Anthropic/Claude |

### OpenAI

| 字段 | 值 |
|------|-----|
| Base URL | `https://api.openai.com` |
| API Key | 您的 OpenAI API Key |
| 模型 | `gpt-4o` |
| 格式 | OpenAI |

---

## 错误码

| HTTP 状态码 | 说明 |
|-------------|------|
| 400 | 请求参数错误 |
| 401 | 未登录或认证失败 |
| 403 | 密钥被禁用或超出限额 |
| 404 | 资源不存在 |
| 429 | 请求过于频繁（外部 API） |
| 500 | 服务器内部错误 |
| 502 | 外部 API 请求失败 |
| 503 | 没有可用的提供商配置 |
