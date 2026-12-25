# WxRelay

[![CI](https://github.com/hughcube/wxrelay/actions/workflows/ci.yml/badge.svg)](https://github.com/hughcube/wxrelay/actions/workflows/ci.yml)
[![Release](https://github.com/hughcube/wxrelay/actions/workflows/release.yml/badge.svg)](https://github.com/hughcube/wxrelay/actions/workflows/release.yml)
[![Go Version](https://img.shields.io/badge/Go-1.24+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](./LICENSE)

[English](./README_en.md) | 简体中文

**WxRelay** 是一个轻量级、单二进制、零损耗的 **微信 ClawBot（腾讯官方 iLink Bot 协议 `ilinkai.weixin.qq.com`）透明代理与多 Agent 并发推送网关**。

它专门解决个人微信 ClawBot 单账号长轮询独占锁（`getupdates`）的限制：**1 个主聊天 Harness（如 OpenClaw）以 100% 协议无损方式透明接入，同时任意数量的本地/云端 AI Agent、CLI 工具或定时脚本可以并发向你的个人微信推送干净文案与文件（PDF、DOCX、ZIP、图片等）**，方便手机端收到后直接转发给他人。

---

## 核心特性

- **100% 无损透明 iLink 代理（`/ilink/bot/*`）**：
  - 原始 JSON 字节级原样透传，不做结构体反序列化重写——绝不丢弃腾讯新增字段（如 `file_item.media` 等），天然抗上游协议升级。
  - **零斜杠指令截胡、零强制前缀污染**，发出的消息与文件保持干净原文，方便直接转发。
  - 自动吞掉下游主聊天的 `notifystop`，防止重启聊天 Harness 误杀整个代理的保活接收态。
  - 基于代际号（Epoch）的单活平滑接管机制：网络闪断/切换零等待，双开误操作时向旧连接返回 `409 Conflict` 并检测防乒乓告警。
- **零冲突固定随机推送路径（`/p_9f3c7a1e8b4d2f60/*`）**：
  - 内置固定随机路径前缀（`/p_9f3c7a1e8b4d2f60/*`），无需额外配置前缀，天然避免与腾讯 `/ilink/*` 路由冲突。
  - 同时支持**服务端一键代传（`/file`）**与**客户端直传腾讯 CDN（`/media/presign` + `/media/send`，中转服务器 0 文件带宽占用）**。
  - 共享下行串行队列：主聊天回复高优先级插队，多 Agent 并发推送温和节流防限流。
- **严格三钥隔离**：
  - 腾讯原生 `bot_token` 使用 **AES-256-GCM** 静态加密落盘，永远不出服务器、永不打日志。
  - 下游严格拆分 `CHAT_KEY`（仅限 `/ilink/bot/*`）与多把独立可吊销的 `PUSH_KEY`（仅限 `/p_9f3c7a1e8b4d2f60/*`），鉴权采用 **SHA-256 常量时间比对**，同时使用 **AES-256-GCM** 静态加密存储以便在 mTLS 控制台内随时按需查看与一键复制。
- **单容器单端口 + mTLS 防穿透与防 CSRF**：
  - 单容器监听单端口（`:8080`），严格按 `API_HOST` / `ADMIN_HOST` 白名单分流，并在管理面强制校验 `X-SSL-Client-Verify == SUCCESS` 及写操作同源 `Origin` / `Sec-Fetch-Site` + `application/json` 防跨站 CSRF，杜绝伪造 `Host` / Domain Fronting 穿透。
  - 内嵌单文件极简 Web 控制台（零外链 CDN），支持浏览器离线生成二维码扫码登录/续期、Key 管理与在线联调测试。
- **轻量持久化与极致低资源**：
  - 聊天正文与文件实体绝不落盘，仅持久化极小加密凭证与游标元数据（`< 10 KB`）；仅在开启 `ret=-2` 补发时于 `DATA_DIR/pending.enc` 写入 **AES-256-GCM 加密**的待补发引用（补发完成立即清理）。
  - Go 静态编译二进制仅 ~7 MB，`FROM scratch` 镜像 < 10 MB，常驻内存 ~20–40 MB，CPU < 1%。
- **新版协议保活、专属控制面指令与加密暂存补发**：
  - 完整对齐官方 `v2.1.10` 保活机制（`notifystart`、`getupdates` 35s 实时探活、按用户隔离的 `context_token` 与游标持久化；容器重启不误发 `notifystop`）。
  - 内置**独立命名空间本机控制指令**（默认 `/wxr`，兼容 `/wxrelay`，管理台支持热改前缀或关闭）：发 `/wxr`（或 `/wxr status` / `replay` / `help`）由 WxRelay 毫秒直回并静默续期 Token、自动补发积压消息，**完全不转发给大模型、绝不占用 `/ping` 等大模型斜杠指令**，并支持双前缀 `//wxr ...` 逃逸透传。
  - 遇 `ret=-2` 时可选启用**AES-256-GCM 加密持久化暂存队列（`pending.enc`）**，容器重启不丢消息，微信发 `/wxr` 即可自动补发。
  - 支持可选的钉钉加签机器人告警，仅在真正需要人工介入时（`-14` 登录过期、`-2` 通道休眠暂存、主聊天双开冲突）精准提醒。
- **零依赖配套 Agent Skill（`wxpush`）**：
  - 内置 [`./skill`](./skill)（Node.js `>= 18` 零 `npm install` 依赖），优先读取 `~/.config/wxrelay/config.json`（兼容 `~/.config/wx/config.json`），默认本地 AES-128-ECB 加密直传腾讯 CDN。

---

## 架构概览

```text
                       ┌── 公开 API 站 (api.wxrelay.example.com)
                       │   · 锁死 Host 头为 api.wxrelay.example.com
                       │   · 清洗 X-SSL-Client-* 头部防伪造
反向代理 (Nginx) ──────┼──────────────────────────────────────────────┐
                       │                                              ▼
                       └── mTLS 管理站 (gui.wxrelay.example.com)      WxRelay (:8080)
                           · 校验客户端证书 (CA + CRL)                ├── API_HOST   -> /ilink/bot/* (CHAT_KEY)
                           · 锁死 Host 头为 gui.wxrelay...            │              -> /<PREFIX>/*  (PUSH_KEY)
                           · 注入 X-SSL-Client-Verify=SUCCESS         │              -> /devops/healthcheck
                                                                      └── ADMIN_HOST -> 内嵌极简管理页 (强验 mTLS)
                                                                              │
                                                                 唯一上游长轮询 (原生 bot_token)
                                                                              ▼
                                                                 ilinkai.weixin.qq.com
```

---

## 快速开始

### 1. Docker Compose 部署（推荐）

参考 [`examples/docker-compose.yml`](./examples/docker-compose.yml) 与 [`.env.example`](./.env.example)：

```bash
mkdir -p wxrelay/data
chown -R 10001:10001 wxrelay/data
cp .env.example wxrelay/.env
cp examples/docker-compose.yml wxrelay/docker-compose.yml
# 编辑 wxrelay/.env，设置 API_HOST、ADMIN_HOST、MASTER_KEY 等变量
cd wxrelay && docker compose up -d
```

生产环境 Nginx 双站点防穿透参考配置：
- 公开 API 站：[`examples/nginx-api.conf`](./examples/nginx-api.conf)
- mTLS 管理站：[`examples/nginx-admin-mtls.conf`](./examples/nginx-admin-mtls.conf)

### 2. 本地调试（无 Nginx mTLS 反代时）

```bash
ADMIN_REQUIRE_MTLS=false ADMIN_DEV_TOKEN=dev-secret DATA_DIR=./data go run ./cmd/wxrelay
```

浏览器访问 `http://127.0.0.1:8080/admin?token=dev-secret` 即可扫码绑定微信 ClawBot 并创建 Key。

### 3. 内置 CLI 子命令

```bash
wxrelay login                 # 终端打印二维码扫码登录
wxrelay key-create <备注名>    # 命令行创建 Push Key
wxrelay chat-key-rotate       # 命令行轮换 CHAT_KEY
```

---

## 接口说明

### 主聊天通道（`/ilink/bot/*`）

携带 `Authorization: Bearer <CHAT_KEY>`。OpenClaw 等标准 iLink 客户端直接配置 `baseUrl` 即可无感接入：

```json
{
  "channels": {
    "openclaw-weixin": {
      "baseUrl": "https://api.wxrelay.example.com",
      "botToken": "chat_xxxxxxxxxxxxxxxx"
    }
  }
}
```

### 多 Agent 推送通道（`/p_9f3c7a1e8b4d2f60/*`）

携带 `Authorization: Bearer <PUSH_KEY>`：

| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /p_9f3c7a1e8b4d2f60/status` | 查询登录状态、`context_token` 距上次刷新秒数、主聊天在线态、待补发数 |
| `POST /p_9f3c7a1e8b4d2f60/text` | 推送干净纯文本：`{"text": "内容", "to_user_id": "可选"}` |
| `POST /p_9f3c7a1e8b4d2f60/file` | 服务端代传 `multipart/form-data`（字段 `file`，可选 `filename`、`as_type=auto\|image\|file`、`caption`） |
| `POST /p_9f3c7a1e8b4d2f60/media/presign` | 申请腾讯 CDN 预签名上传地址，供客户端加密直传（服务器 0 文件带宽） |
| `POST /p_9f3c7a1e8b4d2f60/media/send` | 发送客户端已直传 CDN 的 `file_item` / `image_item` |

---

## 配套 Skill 与 `wxpush` CLI

在 `~/.config/wxrelay/config.json` 写入管理页生成的配置：

```json
{
  "base_url": "https://api.wxrelay.example.com",
  "push_key": "push_your_push_key",
  "direct_cdn": true
}
```

直接使用 Node.js（`>= 18`，零第三方依赖）发送：

```bash
node skill/scripts/wxpush.mjs status
node skill/scripts/wxpush.mjs text "任务已完成，结果如下..."
node skill/scripts/wxpush.mjs file ./report.pdf
node skill/scripts/wxpush.mjs file ./diagram.png --as image --caption "架构图"
```

将 [`./skill`](./skill) 挂载至任意支持 Skill 的 AI Agent，即可直接通过自然语言让 Agent 推消息或文件到个人微信。

---

## 过期机制说明（`ret=-2` 与 `ret=-14`）

1. **`context_token` 休眠或限流（`ret=-2`）**：
   - WxRelay 内置 `notifystart`、35 秒 `getupdates` 实时探活、按用户隔离的 `context_token` 持久化，并在**任意类型入站消息**到达时自动刷新。
   - 若长时间未互动触发 `ret=-2`，开启加密暂存补发后，未发出的消息/已传 CDN 文件引用会加密写入 `DATA_DIR/pending.enc`（容器重启不丢）并触发钉钉通知；在手机微信向 ClawBot 发送 `/wxr`（不打扰大模型）或任意 1 个字，服务将自动补发，无需重跑任务。
2. **微信登录态过期（`ret=-14`）**：
   - 上游轮询立即熔断止损并触发钉钉告警；打开 mTLS 管理页重新扫码即可热恢复，**无需重启容器，下游所有 Key 保持不变**。

---

## 环境变量配置

| 变量名 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `LISTEN_ADDR` | `:8080` | HTTP 监听地址 |
| `API_HOST` | *(空)* | 允许访问 `/ilink/bot/*` 与 `/p_9f3c7a1e8b4d2f60/*` 的 `Host` |
| `ADMIN_HOST` | *(空)* | 允许访问管理控制台与 `/api/*` 的 `Host` |
| `DATA_DIR` | `./data` | 加密状态文件 `state.json` 与 `pending.enc` 存放目录 |
| `MASTER_KEY` | *(自动生成)* | AES-256-GCM 主密钥（留空时自动生成至 `DATA_DIR/.master.key`） |
| `ADMIN_REQUIRE_MTLS` | `true` | 管理端是否强制校验 `X-SSL-Client-Verify: SUCCESS` |
| `ADMIN_DEV_TOKEN` | *(空)* | `ADMIN_REQUIRE_MTLS=false` 时的兜底管理口令（支持 `?token=` 或 Bearer） |
| `ILINK_BASE_URL` | `https://ilinkai.weixin.qq.com` | 上游微信 iLink Bot 接口地址 |
| `SEND_MIN_INTERVAL_MS` | `300` | 下行串行队列最小发送间隔（毫秒） |
| `MAX_UPLOAD_MB` | `50` | 服务端 `/file` 代传模式单文件上限（MB，同时限制最大 2 并发防 OOM） |
| `PENDING_REPLAY_ENABLED` | `true` | 是否启用 `ret=-2` 加密持久化暂存补发队列 |
| `PENDING_REPLAY_TTL_MINUTES` | `120` | 加密暂存队列条目有效期（分钟） |
| `PENDING_REPLAY_MAX_ITEMS` | `20` | 加密暂存队列最大条数 |
| `CONTROL_COMMAND_ENABLED` | `true` | 是否启用本机控制指令（不转发大模型） |
| `CONTROL_COMMAND_PREFIX` | `/wxr` | 本机控制指令前缀（2~24 字符无空格，支持在管理台热修改） |
| `DING_TALK_ROBOT_ENABLED` | `true` | 是否启用钉钉加签机器人告警（需同时配置 URL） |
| `DING_TALK_ROBOT_URL` | *(空)* | 钉钉群机器人完整 Webhook URL |
| `DING_TALK_ROBOT_SECRET` | *(空)* | 钉钉群机器人加签密钥（`SEC...`） |

---

## 安全与贡献

- 安全建议与漏洞披露请见 [SECURITY.md](./SECURITY.md)。
- 欢迎提交 Issue 与 PR，请阅读 [CONTRIBUTING.md](./CONTRIBUTING.md)。

## 开源协议

[MIT](./LICENSE)
