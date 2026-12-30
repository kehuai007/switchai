# SwitchAI - Claude / OpenAI API 聚合网关

一个本地多提供商 API 聚合网关服务，支持 Anthropic Messages、OpenAI Chat、Responses 和 Gemini 原生上游、模型路由、Token 统计、请求历史、配额监控、2FA 等功能，提供统一的本地端点给 VSCode Claude Code 或其他客户端使用。

## 功能特性

### 核心代理
- 🔄 **多提供商管理**：在 Web 界面集中配置多个上游 API（不同 BaseURL / API Key / 模型 / 协议）
- 🎯 **模型路由 / 映射**：为每个服务器密钥声明独立的 `user_model → provider_model` 映射表，支持 OpenAI 兼容的 `GET /v1/models` 网关
- 🔁 **格式自动转换**：支持 Codex 转 Chat 或 Messages、Claude Code 转 Chat、Responses 或 Gemini，覆盖流式（SSE）与非流式
- 🛡️ **重试机制**：500 / 429 / 529 + `overloaded_error` / `rate_limit_error` / 含 `try again` / `high traffic` / `overloaded` / `负载较高` 的错误自动重试（最多 3 次，递增延迟）
- 🗜️ **解压透传**：自动处理 `gzip` / `deflate` / `zlib` / `br` 压缩响应

### 服务器密钥 & 限额
- 🔑 **多服务器密钥**：每个密钥拥有自己的备注、启用开关、限额
- 🚦 **请求次数限额** 可按密钥设置每天和累计请求次数，任一超额返回 403。目前没有按费用拦截的功能。
- 🌐 **多端登录**：每个设备独立 session token，单端登出不影响其他设备

### 余额与限额
- **DeepSeek 账户余额** 可查看充值、赠金和可用余额，按人民币或美元设置最低余额，低于阈值自动尝试备用目标。
- **OpenRouter 兼容额度** 在供应商卡片中按需启用，使用同源查询路径。旧供应商默认不开启。
- 📊 **MiniMax 配额轮询**：每 10s 自动调用上游 `/v1/token_plan/remains`，拉取 5h 区间与 7d 本周两个窗口的用量
- 🎚️ **拦截开关** 每个供应商可单独设置。触发时继续尝试已配置的备用目标。若主目标被拦截且无其他可发送目标，返回 403。
- 🔁 **懒重置**：窗口 EndTime 过期后视为已重置，不再拦截

### 统计 & 历史
- **转发性能、费用估算、用量日历** 分别核对请求与上游尝试的成功率、价格覆盖情况和近 120 天的每日用量。
- 📈 **Token 统计** 按模型、客户端和版本查看请求数、输入、输出、缓存及总 Token
- 📉 **今日统计折线图**：每个密钥 5h / hour / 7d 多桶时间序列，多 Y 轴渲染（ECharts）
- 📜 **请求历史**：最近 1000 条记录入库 SQLite，毫秒级时间戳，详情查看 + JSON 格式化
- ⚡ **WebSocket 实时推送**：`/api/ws`（统计）、`/api/ws/history`（历史）、`/api/ws/config`（配置变更广播）三路推送

### 安全 & 运维
- 🔐 **2FA 登录**：首次访问生成 TOTP 二维码，绑定后每次登录输入 6 位验证码
- 🔁 **2FA Reset**：忘记密钥可用 `-reset` 命令清空并重新绑定
- 🚫 **内网模式**：`-skip` 参数跳过所有认证
- 🛠️ **服务安装**：Windows (`sc`) / Linux (systemd) 系统服务集成，配置文件与数据保留
- 📝 **日志轮转**：按日期时间自动轮转 info / error 日志

## 快速开始

### 一键安装

#### Windows (PowerShell)

```powershell
# 下载并安装为系统服务
irm https://github.com/kehuai007/switchai/releases/latest/download/switchai-windows-amd64.exe -OutFile switchai.exe; .\switchai.exe -install
```

#### Linux

```bash
# 下载并安装为系统服务
curl -L -o switchai https://github.com/kehuai007/switchai/releases/latest/download/switchai-linux-amd64 && chmod +x switchai && sudo ./switchai -install
```

---

## 界面
![主界面](pic/01.png)

![消耗界面](pic/02.png)
![日志详细](pic/03.png)

### 开发模式

```bash
# 安装依赖
go mod tidy

# 直接运行
go run main.go

# 指定端口运行
go run main.go -port 8080

# 跳过认证（内网部署）
go run main.go -skip
```

### 生产部署

```bash
# 构建所有平台版本
build.bat   # Windows
# 或
./build.sh  # Linux

# 输出文件在 dist/ 目录:
# - switchai-windows-amd64.exe (web资源已内嵌)
# - switchai-linux-amd64       (web资源已内嵌)
```

**注意**: Web 静态资源（含 ECharts）已通过 `go:embed` 打包进二进制文件，单文件部署，无需额外依赖。

## 命令行参数

```bash
# 默认端口(7777)启动，首次访问会显示 2FA 设置页面
switchai-windows-amd64.exe

# 指定端口启动
switchai-windows-amd64.exe -p 8080

# 安装为系统服务
switchai-windows-amd64.exe -install

# 安装为系统服务并指定端口
switchai-windows-amd64.exe -install -p 8080

# 卸载系统服务
switchai-windows-amd64.exe -uninstall

# 跳过认证模式（内网部署，无需密钥密码）
switchai-windows-amd64.exe -skip

# 重置 2FA（忘记密钥时使用，会清空所有 session）
switchai-windows-amd64.exe -reset
```

**首次启动**: 首次访问时，会显示 2FA 二维码，绑定 authenticator 应用后使用生成的 6 位验证码登录。若忘记密钥，使用 `-reset` 命令重置。

**登录保护**　首次绑定二维码由 SwitchAI 本机生成。首次绑定和普通登录共用 IP 计数。同一 IP 连续输错 5 次会被禁止验证 30 分钟。在此期间，正确和错误的验证码均返回原有的 HTTP 401 和“验证码错误”，没有额外的错误码、重试提示或新会话。封禁期间提交不会延长时长。未达到 5 次时，成功验证或距离上次失败满 30 分钟会清零。计数和封禁保存在 `config.db` 中，重启后仍有效。

默认按直接连接的 IP 计数。通过反向代理部署时，可设置 `SWITCHAI_TRUSTED_PROXIES` 指定可信的代理 IP 或 CIDR，多个值以逗号分隔。只在这些代理会正确设置客户端地址时启用。共享出口的客户端可能共用计数。

**内网部署**　使用 `-skip` 启动会跳过管理页面和管理 API 的登录检查。验证码接口仍应用上述规则。模型 API 的服务器密钥验证保持不变。

## 服务安装

### Windows

服务安装路径: `C:\Program Files\SwitchAI`

```bash
# 安装服务 (需要管理员权限)
switchai-windows-amd64.exe -install

# 服务管理命令
sc start SwitchAI
sc stop SwitchAI
sc query SwitchAI

# 卸载服务 (保留数据文件)
switchai-windows-amd64.exe -uninstall
```

**注意**: 卸载服务时会保留配置文件、历史记录和日志文件，只删除二进制程序。

### Linux

服务安装路径: `/usr/local/bin`

```bash
# 安装服务 (需要 root 权限)
sudo ./switchai-linux-amd64 -install

# 服务管理命令
sudo systemctl start switchai
sudo systemctl stop switchai
sudo systemctl status switchai
sudo systemctl enable switchai  # 开机自启

# 卸载服务 (保留数据文件)
sudo ./switchai-linux-amd64 -uninstall
```

## Web 界面

访问地址: `http://localhost:7777`

### 页面说明

1. **首页** (`/`) - 提供商管理、模型映射、服务器密钥、配额卡片、密钥今日统计
2. **使用统计** (`/stats.html`) - 按模型和日期查看 Token 使用情况
3. **请求历史** (`/log.html`) - 分页筛选请求记录并查看请求和响应详情

### 首页关键功能

- **提供商卡片**：显示名称、BaseURL、激活开关、模型清单、测试连接、删除
- **模型映射**：每个服务器密钥下可声明 `user_model → provider_model` 映射（客户端用 `user_model` 调用，网关替换为 `provider_model` 转发）
- **配额卡片**：MiniMax 提供商自动展示 5h 区间 / 7d 本周两个横向进度条 + 重置时间，可启用「额度不足时拦截」开关
- **密钥今日统计**：点开每个密钥的「今日统计」按钮，按 5h / 1h / 7d 桶渲染请求数 / 总 Tokens 折线图

### 统计视图与费用

「使用统计」保留原来的模型和客户端用量，新增三个视图。性能和估价从升级后的请求开始采集，不回推旧日志的成功率和费用。新增统计不改变网关请求计数、配额和路由。

- **转发性能** 按网关最终状态统计成功率，进入路由后最终返回 2xx 的请求计为成功。用户取消计入分母。实际发出的每次上游请求独立计数，跳过的候选不计次。主模型拒图、备用成功时，用户为 1/1，上游为 1/2。计数接口单列。每个供应商、模型的最终请求数仅包含由该目标结束的请求。
- **首个有效增量** 从收到请求到上游首个非空文本、推理或工具增量，包含前序重试和切换。仅使用成功且耗时有效的流式样本。显示中位数、P95 和样本量。速度按输出 Token 总和除以从首增量到结束的总秒数估算，排除输出不足 8 个 Token 的样本。
- **费用估算** 选择供应商和上游实际返回的模型名，未返回时采用目标模型名。四项单价使用每百万 Token 的人民币或美元，依次为新增输入、输出、缓存读、缓存写。OpenAI 输入中包含的缓存读先扣除一次。每次上游尝试按开始时刻选取最近生效的价格版本，结算后固定关联，补录或调价不会修改旧账。免费项目明确填 0，未报价单列，不计入已知总价。仅估算明确返回用量的生成请求，包含失败尝试报告的用量。计数接口不估价。套餐实付按付款日期和币种单独登记，不与按量估算相加。
- **用量日历** 按服务器本地日期展示最近 120 天的请求次数、Token 总量。已有数据从模型小时汇总读取。服务观察到但没有用量的日期显示零，旧记录缺失或全天离线的日期保留为空。点击色块查看当天数值。
- **清空统计** 同步清除对应的性能与估价明细及套餐付款，保留价格版本和路由配置。新统计表不存放请求体、图片、提示词、请求头或密钥。

### 接入模板和配置迁移

管理概览 → API 提供商 → 接入模板。选择 Anthropic Messages、OpenAI Chat、OpenAI Responses 或 Gemini 原生，查看请求示例并预填上游协议。示例使用 `SWITCHAI_URL`、`SWITCHAI_KEY` 和模型别名。

旧配置与旧版模板未设置 `upstream_protocol`，继续按 `is_openai_format` 路由。`preferred_api` 只保留模板偏好。原有 Anthropic 兼容模式会自动将 Codex Responses 请求转换为 Messages，主用和备用供应商都沿用 Bearer 鉴权，无需重新保存配置。要让只支持 Chat 的旧桥接接收 Codex 请求，请在「编辑 → 上游协议」中明确选择 OpenAI Chat Completions。改回原兼容模式即可恢复原路由。

导出 JSON 只包含版本、名称、协议、能力限制、地址和模型清单，剔除地址中的登录信息、查询参数和片段。文件可能含内网地址，分享前请复核。导入先预览，跳过同名或接入配置重复的条目，可取消或选择部分导入。最多 100 条、1 MiB。新供应商默认停用且无密钥，需自行填好密钥后启用。导入不会更改现有密钥和模型映射。

### 连接测试与转发超时

- 供应商卡片上的「检测地址」根据已保存的 API 格式发送一次 POST。Chat 使用 `/v1/chat/completions`，Messages 使用 `/v1/messages`，固定 Responses 使用 `/v1/responses`，Gemini 使用首个模型的 `:generateContent` 路径。保留桥接路径前缀，已有 `/v1` 时不会重复添加。
- 检测只发送空 JSON `{}`，请求体不含模型或提示词，也不带密钥、查询参数或登录信息，最多等待 5 秒，不跟随重定向，不改变健康统计。HTTP 401 / 403 可能表示需要认证，400 / 422 可能是空请求触发了参数校验。404 时请核对路径和协议。即使返回 200，也要通过「编辑 → 测试模型」验证真实调用。模型和密钥测试单次 HTTP 请求最多等待 5 分钟。
- 网关默认每个目标最多尝试 3 次，保留原有网络错误、过载和参数兼容重试。每次向上游发完请求后最多等待 30 分钟接收响应头，单次读取最多空闲 180 秒，默认不限制整次请求时长。客户端或中间代理仍可能提前断开。
- 在「编辑服务器密钥 → 模型映射 → 路由策略」中可为单条映射设置预算。尝试次数含首次发送，跳过的候选不计次。总时长覆盖重试等待、切换和响应读取。填 0 或留空沿用默认。

| 可选 `routing` 字段 | 范围 | 默认行为 |
| --- | --- | --- |
| `max_attempts` | 1–6 次 | 每个目标最多 3 次 |
| `total_attempts` | 1–24 次 | 目标数乘以单目标上限，最多 24 次 |
| `header_seconds` | 1–86400 秒 | 默认等待响应头 1800 秒。自定义值从发起该次上游请求开始计时，包含连接及上传 |
| `first_byte_seconds` | 1–86400 秒 | 收到响应头后等待流式首字节，默认跟随读取空闲值 |
| `idle_seconds` | 1–86400 秒 | 单次读取空闲 180 秒 |
| `non_stream_seconds` | 1–86400 秒 | 单次非流式请求不限总时长 |
| `total_seconds` | 1–86400 秒 | 整条队列不限总时长 |

### 供应商健康与恢复

供应商卡片每 5 秒更新。每个目标完成内部重试后计一次结果，成功率取最近最多 50 个成功或故障样本。连续 3 次限流，或连续 3 次网络、超时及服务故障会冷却 60 秒。冷却结束后仅允许一个真实请求探测，成功恢复，故障则重新冷却。手动检测、请求参数错误、拒图和客户端取消不作为供应商故障。健康状态保存在进程内，服务重启后重新积累。

有可用备用时跳过冷却目标。没有可行备用时仍允许使用主目标，维持原单目标映射的可用性。半开探测仍然互斥。限流后优先尝试独立供应商，模型明确拒图时可改用同一供应商下的视觉模型。

### 请求历史功能

- **分页浏览**：最近 1000 条请求，每页 20 条
- **毫秒级时间戳**：精确到毫秒的时间显示 `2026-06-30 16:04:12.345`
- **客户端与版本号** 在桌面列表和手机卡片上直接显示。可单独筛选或与模型、供应商、密钥等条件组合筛选。选择客户端后，版本下拉框会列出该客户端在最近 1,000 条记录中出现过的版本。
- **识别范围** 以网关实际收到的 `User-Agent` 等字段为准。转发服务可能改写这些字段。客户端无法识别或缺少版本号时，可以选「未识别客户端」或「未提供版本」。列表和实时推送不含完整请求头。
- **详情查看** 点击「详情」可查看筛选后的请求头、对话内容、流式响应和用量。
- **转发轨迹** 列表中的「重试 / 切换」分别统计同一目标再次发送、改投其他目标。按拒图后切换、含图直达、配额不足、限流、超时或取消等筛选。详情显示每次发送与跳过、模型、协议、图片块数、响应状态、耗时和输出情况。失败上游明确返回的 Token 只记在对应步骤里，重试和切换不会多计客户请求。旧记录显示「未记录」。
- **JSON 格式化**：一键格式化 JSON 请求 / 响应体

## 模型路由与 `/v1/models`

SwitchAI 在 `user_model` 与 `provider_model` 之间建立解耦：

- 客户端（Claude Code、Cursor、其他 OpenAI 客户端）通过 **服务器密钥** + **`user_model`** 调用网关
- 网关根据「该密钥下声明的映射」选择具体 provider，并把请求里的 `model` 字段替换为 **`provider_model`** 后转发
- 调用方无需感知上游实际模型名；映射缺失返回 403 / 500

`GET /v1/models` 返回该 Bearer key 可见的、目标 provider 处于 active 状态的映射目标列表，形状兼容 OpenAI：

```json
{
  "object": "list",
  "data": [
    { "id": "claude-sonnet-4-6", "object": "model", "created": 1719715200, "owned_by": "switchai" }
  ]
}
```

## 协议转换

每个供应商可指定上游协议。下表中的「跳过」表示不向该目标发请求，有备用时继续检查队列。

| 上游设置 | Claude Messages 入站 | OpenAI Chat 入站 | Codex Responses 入站 | Messages 计数 |
| --- | --- | --- | --- | --- |
| Anthropic 兼容模式 | 原生 | 转 Messages | 转 Messages | 原生 |
| OpenAI 兼容模式 | 转 Chat | 原生 | 原生 | 跳过 |
| `messages` | 原生 | 转 Messages | 转 Messages | 原生 |
| `chat` | 转 Chat | 原生 | 转 Chat | 跳过 |
| `responses` | 转 Responses | 跳过 | 原生 | 跳过 |
| `gemini` | 转 Gemini | 跳过 | 跳过 | 跳过 |

- **协议与认证**　兼容模式沿用原来的 Bearer。固定 Messages 使用 `x-api-key`，Chat 和 Responses 使用 Bearer。Gemini 使用 `x-goog-api-key`，根地址默认补 `/v1beta`，也可显式指定 `/v1` 或 `/v1beta`。流式路径使用 `:streamGenerateContent?alt=sse`。Gemini 目前作为上游接收 Claude 请求。
- **逐模型配置**　打开「编辑」后，模型名称中的每一项独占一行。搜索只筛选列表，不会删除其他行。勾选代表允许，取消勾选「工具」或「流式」只影响这一行。旧版提供商限制可继续读取，在新界面保存时会分别写入各模型。
- **模型能力**　在首页点模型名，或在提供商编辑窗口找到「模型能力」。新增模型默认勾选文本，按公开规格或名称预选其他能力。桥接别名以实际接入为准，保存后生效。类型不匹配时按原顺序尝试备用模型。图片带提示词时请同时勾选「文本」和「图片」。「含图直达兜底」仍优先跳过主模型。
- **Token 设置**　「上下文窗口」「最大输入」「最大输出」分三列展示，各列可单独清空、选用 32K、128K、1M 等预设或填写精确 Token 数。新增模型缺少窗口信息时，默认填 256K，浅绿色标识。最大输入、最大输出未明确时留空，保存后仍为空。1K 为 1,024，1M 为 1,048,576。最大输入和最大输出均不能单独超过总窗口。数值仅用于界面和 [模型列表查询](api.md#查询模型能力)，不会限制请求。
- **工具与历史**　支持文本、图片、并行函数调用、调用 ID 和结果续传。Codex 的命名空间函数在发出时展开，返回时按本次请求恢复分组。Chat 的工具消息只能放文本，工具结果里的图片随同对应的调用 ID 放在紧随其后的用户消息中。Gemini 带签名的调用通过临时工具 ID 关联，进程内最多保留 1024 条、有效期 1 小时。重启、过期或切换供应商后缺失签名会拒绝该次转换。
- **Codex 自定义工具**　支持顶层 `tools` 和 Responses Lite 的 `additional_tools` 声明。转 Chat 或 Messages 时，自定义工具使用单个字符串参数 `input`，保留命名空间和调用 ID。网关会把语法说明交给上游，并在流式参数收齐后将原始字符串返回给客户端。工具由客户端执行。工具结果里的图片同样参与含图直达、拒图切换和文件引用保护。
- **边界**　需要服务端状态的 `previous_response_id`、`item_reference`、远端内置工具、加密推理记录等不能转换到普通对话接口。网关会继续寻找能保留原请求的目标。没有可用路径时返回明确错误。原生 Responses 请求仍可完整透传。流式生成开始后遇到异常，不会补发成功事件或重放请求。

### Claude Code 和 Codex 接入

在「管理概览 → API 服务器密钥 → 客户端接入」选择客户端、密钥和模型别名。预览按当前网页地址生成，展示主备协议、图片限制，以及此密钥和别名最近 100 条请求中匹配的客户端版本、状态与成功切换记录。版本来自客户端请求头。预览不发起模型调用，不扫描客户端文件，也不包含服务器密钥。

- **Claude Code**　将预览中的 `env` 合并到 `~/.claude/settings.json`，另将 `ANTHROPIC_AUTH_TOKEN` 环境变量设为所选服务器密钥。Base URL 使用 SwitchAI 根地址。
- **Codex**　将片段合并到 `~/.codex/config.toml`，另设置 `SWITCHAI_KEY` 环境变量。Base URL 以 `/v1` 结尾。使用 Chat 或 Messages 转换时，预览会勾选 `web_search = "disabled"`，可手动取消。Codex 默认附带的可选缓存搜索在 Chat 或 Messages 转换时会被跳过，响应头 `X-SwitchAI-Skipped-Tools` 标记为 `web_search`。需要实际搜索时请选择支持该工具的原生 Responses 目标。
- **CC Switch**　可在相应客户端添加自定义直连供应商，分别选择 Messages 或 Responses，使用相同地址、服务器密钥及别名。由 SwitchAI 维护有序主备列表。若通过 CC Switch 本地路由接入，建议只在一层开启故障转移，避免重复请求。

### 图片与兜底模型

在「编辑服务器密钥 → 模型映射」中勾选「兜底」，选择已确认可处理图片的备用服务商和模型。「路由策略」可按顺序配置最多 8 个备用目标，支持上移、下移、禁用、移除和标记「仅文本」。同一供应商可选多个不同模型。所有尝试都从原始请求重建，跳过已禁用、不可用、额度不足或协议不兼容的目标。含图请求跳过标为「仅文本」的备用目标，绝不靠删除图片来继续。

- **主模型只能处理文字**时，建议同时勾选「含图直达兜底」。当前消息、历史消息或工具结果含图时，网关直接把请求交给备用模型。纯文字请求沿用原路由。原有映射默认关闭此选项。
- **主模型通常能看图**时，单独启用「兜底」即可。网关会识别含图请求的明确拒图错误，包括 HTTP 400、422、200 响应中的错误对象以及流开始时的错误事件。正常回复中的“看不到图片”不会触发第二次调用。流已开始输出后不会重放。
- Messages、Chat 和 Responses 可传递 Base64 图片和图片 URL。Gemini 使用 `inlineData` 与 `fileData`，链接由上游处理，网关不下载图片。无法完整转换的图片引用会尝试兼容的备用目标，或返回明确错误。请求日志中可通过响应头中的 `X-Request-Id` 查询各次尝试和切换原因。
- `POST /v1/messages/count_tokens` 只走 Messages 计数端点。计数请求不会被转换为生成请求。
- `SWITCHAI_MAX_REQUEST_MIB` 控制请求大小，`SWITCHAI_MAX_RESPONSE_MIB` 控制解压后的非流式响应大小与 SSE 单行上限，单位为 MiB，默认均为 64。历史中每个请求体、响应体超过 4 MiB 时仅记大小和省略提示，转发仍使用完整内容。

## DeepSeek 账户余额

在「管理概览」的供应商卡片点「余额与限额」，选择「DeepSeek 账户余额」。选择账户币种，填写最低余额，按需勾选「余额不足时自动尝试备用模型」。旧配置默认不查询，切换到「默认设置」即可关闭。切换查询方式会替换原来的自定义查询路径。

- 管理首页顶部会列出已激活并配置了 DeepSeek 余额查询的供应商，可查看每个账户的可用余额、充值余额、赠金、上次查询时间和下次查询倒计时。没有余额数据时用 `—` 标示。
- 网关每 10 秒检查一次到期任务，每个账户约 60 秒刷新一次。即使关闭浏览器，后台轮询仍会继续。各个页面复用同一份缓存，倒计时只更新文字。空闲页面每 10 秒收到一次 WebSocket 摘要，显示时间可能稍晚于实际查询。
- 只查询已激活且已配置 API Key 的供应商。使用供应商的 Bearer 密钥，约每分钟发一次 `GET /user/balance`，也可点「刷新余额」。参考 [DeepSeek 官方余额接口](https://api-docs.deepseek.com/zh-cn/api/get-user-balance/)。查询地址使用供应商原有的协议、主机和端口，不带 `/v1` 或 `/anthropic` 前缀，不跟随重定向。中转服务须自行支持同源的这个接口。更换供应商地址后需重新开启。
- 以 `total_balance` 为准，已包含充值与赠金。人民币和美元分开核对。最低余额可精确到分。例如设为 5.00 元，余额 4.999 元会跳过该供应商，余额 5.00 元继续使用。若接口明确报告 `is_available=false`，也视为余额不足。关闭自动切换后只展示余额。
- 请求转发只查内存。查询失败、数据缺失、币种不符或两分钟没有新数据时暂停拦截。余额恢复并刷新成功后自动恢复使用。余额不足的候选不消耗尝试次数，不改变图片直达、拒图切换、跨协议转发和流式输出后的处理规则。
- 若主目标已因余额不足被跳过且没有其他可发送目标，网关返回 403 和 `window="balance"`。请先在模型映射中配置合适的备用目标。

## OpenRouter 兼容限额

在供应商卡片点「余额与限额」，选择「OpenRouter 兼容限额」，填写同源绝对路径，例如 `/api/v1/key` 或 `/bridge/api/v1/key`。该路径从域名根目录开始。参考 [OpenRouter 当前密钥接口](https://openrouter.ai/docs/api/api-reference/api-keys/get-current-api-key)。

- 默认不开启。启用后仅为已激活且设置密钥的供应商每 10 秒查询一次，向相同协议、主机和端口发送 GET，使用该供应商的 Bearer 密钥。请求不跟随重定向，不继承 Base URL 的登录信息或查询参数。修改 Base URL 后需重新配置查询路径。「检测地址」仍然不带密钥。
- 响应示例 `{"data":{"limit":100,"limit_remaining":74.5,"limit_reset":"monthly"}}`。优先按剩余额度计算已用比例。缺少剩余额度时使用对应窗口的 `usage_daily`、`usage_weekly`、`usage_monthly`，无周期时使用 `usage`。`limit: null` 表示未设限额。
- 使用供应商现有的拦截开关与阈值。只有最新有效数据达到阈值且开关开启时才跳过该目标。有备用时沿用当前队列和图片能力检查。接口失败、数据不完整、有效期已过或 40 秒没有成功更新时暂停拦截。恢复有效查询后重新判断。更新时间显示在卡片中。

## 配额监控（MiniMax Token Plan）

针对 BaseURL 命中 `minimaxi.com` 或其子域的 active provider，后台每 10s 调用一次：

```
GET https://api.minimaxi.com/v1/token_plan/remains?model=general
Authorization: Bearer <provider.APIKey>
```

返回的 `interval`（约 5h 区间）与 `weekly`（约 7d 本周）窗口同时缓存到内存，包含 `used_percent` / `remaining_percent` / `reset_in_sec` / `reset_in_human` 等字段。

- **展示**：首页每个 provider 卡片显示两条横向进度条
- **拦截**：开启拦截且最新有效窗口达到设定阈值（默认 99%）时，网关跳过该目标。若主目标额度不足且无可用备用，则返回 403：

```json
{
  "error": "上游账户额度不足(区间窗口已用 99.5%)，将于 2h13m 后重置",
  "window": "interval",
  "used_percent": 99.5,
  "reset_in_sec": 7980
}
```

窗口 `end_time` 已过视为已重置，自动退出拦截状态。

## 数据存储

数据目录: `./.switchai/`（Windows 为 `%USERPROFILE%\.switchai\`）

| 文件 | 内容 |
| --- | --- |
| `config.db` (SQLite) | 提供商、服务器密钥、模型映射、2FA、会话、配额拦截开关 |
| `stats.db` (SQLite) | `usage_records`、`provider_stats`、`key_stats`、`key_daily_stats` |
| `history.db` (SQLite) | 请求 / 响应历史（最多 1000 条，自动清理） |
| `logs/` | 按日期时间轮转的 `info_*.log` / `error_*.log` |

## 配置 VSCode Claude Code

```json
"claudeCode.environmentVariables": [
    { "name": "ANTHROPIC_AUTH_TOKEN", "value": "sk-xxxxxxxxxxxxxxxx" },
    { "name": "ANTHROPIC_BASE_URL",    "value": "http://localhost:7777" },
    { "name": "ANTHROPIC_MODEL",       "value": "claude-sonnet-4-6" }
]
```

`ANTHROPIC_AUTH_TOKEN` 填 Web 界面「服务器密钥」页生成的 `sk-xxxx` 值（不是上游 provider 的 API Key）。`ANTHROPIC_MODEL` 必须与该密钥下某条映射的 `user_model` 一致。

## API 端点

> 除 `POST /api/login`、`POST /api/totp/*` 外，其余 `/api/*` 路由均要求登录（`-skip` 模式下跳过）；`/api/totp/status` 也无需登录。

### 认证

- `POST /api/login` - 使用 2FA 验证码登录
- `POST /api/logout` - 登出当前设备
- `POST /api/totp/setup` - 首次设置（生成密钥、otpauth URL 和本地二维码）
- `POST /api/totp/verify` - 绑定 2FA
- `GET  /api/totp/status` - 查询 2FA 启用状态

### 提供商管理

- `GET /api/provider-templates` 导出无凭据模板
- `POST /api/provider-templates/preview` 预览导入冲突
- `POST /api/provider-templates/import` 新增选中项，提交时再次校验冲突
- `PUT /api/providers/:id/quota-source` 传入 `{"deepseek":{"currency":"CNY","threshold_cents":500,"block_enabled":true}}` 启用余额查询并设置最低余额为 5 元。`currency` 也支持 `USD`，金额单位为分或美分。
- `POST /api/providers/:id/balance/refresh` 立即刷新已启用的 DeepSeek 账户余额。`GET /api/providers` 的 `quota_interval.balance` 返回本次结果。
- `PUT /api/providers/:id/quota-source` 传入 `{"path":"/api/v1/key"}` 开启桥接查询，传入空路径恢复默认

- `GET    /api/providers` - 列出所有 provider（API Key 字段为空）
- `POST   /api/providers` - 添加 provider
- `PUT    /api/providers/:id` - 更新 provider（API Key 为空则保留原值）
- `DELETE /api/providers/:id` - 删除（存在映射时返回 409）
- `POST   /api/providers/:id/activate` - 切换激活状态
- `GET    /api/providers/health` - 按供应商 ID 返回健康、冷却、近期成功率样本和上一次切换
- `POST   /api/providers/:id/reachability` - 按供应商协议检测对话接口，返回实际路径、是否收到响应、HTTP 状态和耗时
- `POST   /api/providers/:id/test` - 用选定模型 + 格式测试连通
- `POST   /api/providers/fetch-models` - 用 `{base_url, api_key, is_openai_format, upstream_protocol}` 按上游协议拉取模型
- `GET    /api/server-keys/:id/client-preview?client=codex&model=别名` - 只读检查接入配置，客户端可选 `codex` 或 `claude`
- `POST   /api/providers/:id/fetch-models` - 编辑弹窗中拉取（用已存 provider 凭证）
- `PUT    /api/providers/:id/quota-block-enabled` - 切换该 provider 的额度拦截开关

### 服务器密钥

- `GET    /api/server-keys` - 列出所有密钥
- `POST   /api/server-keys` - 添加（自动生成 `sk-` 值）
- `PUT    /api/server-keys/:id` - 更新（名称 / 限额 / 启用状态）
- `DELETE /api/server-keys/:id` - 删除
- `POST   /api/server-keys/generate` - 仅生成 `sk-` 字符串（不入库）
- `GET    /api/server-keys/:id/stats` - 累计统计 + IP 列表
- `GET    /api/server-keys/:id/today-stats?bucket=5h|hour|7d` - 桶状时间序列
- `POST   /api/server-keys/:id/test` - 真实走代理的端到端连通测试

### 模型映射

- `GET    /api/server-keys/:id/mappings` - 列出该 key 的全部映射
- `POST   /api/server-keys/:id/mappings` - 新增映射
- `PUT    /api/server-keys/:id/mappings/:mapping_id` - 更新
- `DELETE /api/server-keys/:id/mappings/:mapping_id` - 删除

原有 `fallback_enabled` 控制整个队列，`fallback_on_image` 控制含图直达。`fallback_provider_id`、`fallback_provider_model` 仍指定第一个备用目标。`routing.first_disabled` 和 `routing.first_text_only` 分别控制它的禁用和仅文本状态。其余目标按 `routing.extra_fallbacks` 数组顺序尝试。下方示例为映射字段片段，需替换成实际的供应商 ID 和模型。

```json
{
  "fallback_enabled": true,
  "fallback_on_image": false,
  "fallback_provider_id": "provider-b",
  "fallback_provider_model": "text-model",
  "routing": {
    "first_text_only": true,
    "extra_fallbacks": [
      {"provider_id": "provider-c", "model": "vision-model", "disabled": false, "text_only": false}
    ],
    "max_attempts": 2,
    "total_attempts": 5
  }
}
```

旧映射升级后主备与开关不变。旧客户端 PUT 省略 `routing` 时保留已保存的策略，传 `"routing": {}` 恢复默认并移除额外目标。回退到单备用时先确认表格里的第一个备用适合图片，再清空扩展策略。旧程序只读取第一备用且无法识别「禁用」及「仅文本」。回退程序无需覆盖用量数据库。

### 统计 & 历史

- `GET    /api/stats` - 当前全局摘要
- `GET    /api/stats/daily` - 今日 + 历史每日摘要
- `POST   /api/stats/reset` - 重置所有统计
- `POST   /api/stats/reset/:provider_id` - 重置指定 provider 统计
- `GET /api/stats/insights?range=7d` 获取性能、费用和日历，支持 `1d`、`7d` 和 `30d`
- `POST /api/stats/prices` 追加价格版本，生效时间 `effective_ms` 为 Unix 毫秒
- `POST /api/stats/payments` 登记套餐付款，`DELETE /api/stats/payments/:payment` 删除单笔付款
- `GET    /api/history?page=1&page_size=20` - 分页历史。可用 `client` 和 `client_version` 精确匹配，值为 `__unknown__` 时匹配缺失值。`route` 可选 `switched`、`retried`、`image_switched`、`image_route`、`http_429`、`quota`、`timeout`、`canceled`、`failed` 等。
- `GET    /api/history-filter-options` - 提供当前客户端、版本号及对应关系（`clients`、`client_versions`、`versions_by_client`）。
- `GET    /api/history/:id` - 单条历史详情

### WebSocket

- `GET /api/ws` - 实时统计推送
- `GET /api/ws/history` - 实时新增历史推送
- `GET /api/ws/config` - 配置变更广播（`provider_added`、`key_updated`、`mapping_deleted` 等事件，回声头 `X-Client-Token` 避免自更新循环）

### Claude / OpenAI API 代理

- `GET  /v1/models` - 返回该 Bearer key 可见的 active 映射目标
- `ANY  /v1/*` - 代理 Chat、Messages、Responses 和模型列表请求，按请求格式 + 映射转发到目标 provider

## 项目结构

```
switchai/
├── main.go                  # 入口：CLI 解析、生命周期、路由注册
├── build.bat / build.sh     # 多平台构建脚本
├── go.mod / go.sum          # Go 依赖
├── providers.json           # 默认 provider 配置示例
├── appdata/                 # 数据目录初始化（.switchai）
├── config/                  # SQLite 配置层（Provider / ServerKey / ModelMapping / TOTP / Session / Quota）
├── quota/                   # MiniMax、DeepSeek 与兼容限额轮询、拦截决策
├── proxy/                   # /v1/* 代理 + 格式转换 + 重试 + 解压
├── stats/                   # Token / 请求次数 / 限额统计
├── history/                 # 请求 / 响应历史（SQLite + WebSocket 推送）
├── logger/                  # 日志轮转（info / error 双通道）
├── service/                 # Windows sc / Linux systemd 服务安装
├── update/                  # 自动更新骨架（暂未启用）
└── web/
    ├── web.go               # Web API（embed 静态资源）
    ├── ws_config.go         # 配置变更 WebSocket 广播
    └── static/
        ├── index.html       # 管理首页（含 ECharts 折线图）
        ├── log.html         # 全局统计
        └── vendor/
            └── echarts.min.js   # 本地内嵌的 ECharts 5
```

**特性**: 使用 `go:embed` 将 Web 静态资源（含 ECharts）打包进二进制，单文件部署。

## 依赖技术栈

| 组件 | 技术 |
| --- | --- |
| Web 框架 | Gin (`github.com/gin-gonic/gin`) |
| 数据库 | SQLite (`modernc.org/sqlite`) |
| WebSocket | `gorilla/websocket` |
| 2FA | `pquerna/otp` (TOTP) |
| UUID | `google/uuid` |
| 压缩 | `andybalholm/brotli`、`compress/gzip`、`compress/flate`、`compress/zlib` |
| 图表 | ECharts 5（本地 vendor） |
| CORS | `gin-contrib/cors` |

## 使用场景

1. **多账号 / 多上游管理**：在一个本地端点下管理多个 Claude / OpenAI 兼容上游，按需切换或映射不同模型
2. **协议互通**：用 OpenAI 客户端调 Anthropic Claude，或反之
3. **额度控制** 为每个服务器密钥设置独立的请求次数限额，订阅 MiniMax Token Plan 后可启用额度自动拦截
4. **请求审计**：所有请求 / 响应落库 SQLite，方便回溯
5. **内网代理**：用 `-skip` 模式在公司内网部署统一的 API 网关

## 系统要求

- Go 1.21 或更高版本（构建时）
- Windows 10+ 或 Linux（systemd）
- 服务安装需要管理员 / root 权限

## 注意事项

- 配置文件 `config.db` 包含敏感信息（API Key），请勿提交到版本控制
- 历史记录 `history.db` 可能包含敏感数据，注意保护
- 建议在本地网络环境下使用，不要暴露到公网
- Token 统计数据保存在 SQLite 中，重启服务后会保留
- 请求历史持久化到文件，重启后会自动加载

## 九点九折开通MiniMax

🚀 MiniMax Token Plan
订阅一份套餐，解锁最新模型 —— 前沿 Coding 能力、1M 超长上下文、原生多模态，图文音视频共用套餐额度。
🎁 邀友双赢福利
好友订阅享 9折 + Builder 权益，邀请人得 10% 返利 + 社区特权！
立即订阅：https://platform.minimaxi.com/subscribe/token-plan?code=nAAsoATPsf&source=link

![alt text](pic/MiniMax_TokenPlan_UsageReport.png)

## 请喝杯蜜雪冰城
![alt text](pic/ScreenShot_2026-06-29_212413_090.png)

MIT