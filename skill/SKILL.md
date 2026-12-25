---
name: wxpush
description: 当需要将任务结果、提醒文案、或本地生成的文件/图片推送到用户的个人微信（方便手机查收或直接转发给他人）时使用。通过 WxRelay 自托管网关发送，支持文本与文件直传微信 CDN。
---

# wxpush —— 个人微信消息与文件推送技能

通过本机零依赖脚本 `scripts/wxpush.mjs` 调用自托管 `wxrelay` 网关，将干净的文本消息或任意文件（PDF / Word / Excel / ZIP / 图片 / 视频等）直接发送到用户的个人微信（微信 ClawBot）。

## 前置配置（用户侧一次配置）

脚本默认读取 `~/.config/wxrelay/config.json`（兼容回退 `~/.config/wx/config.json`，也可通过 `WXRELAY_CONFIG` 或 `WXRELAY_BASE_URL` + `WXRELAY_PUSH_KEY` 覆盖）：

```json
{
  "base_url": "https://api.wxrelay.example.com",
  "push_key": "push_<your_push_key>",
  "direct_cdn": true
}
```

> 严禁在对话日志或代码仓库中打印、提交 `push_key` 明文。

## 常用命令

1. **检查通道状态**
   ```bash
   node <skill_dir>/scripts/wxpush.mjs status
   ```
2. **推送纯文本消息（原文直发，无前缀污染，方便直接转发）**
   ```bash
   node <skill_dir>/scripts/wxpush.mjs text "这是需要发给手机或直接转发的干净内容"
   ```
   多行长文本可用 `--stdin`：
   ```bash
   node <skill_dir>/scripts/wxpush.mjs text --stdin <<'EOF'
   第一行内容
   第二行内容
   EOF
   ```
3. **推送本地文件或图片（默认 `direct_cdn: true`，本地 AES-128-ECB 加密直传腾讯 CDN，零中转服务器带宽）**
   ```bash
   node <skill_dir>/scripts/wxpush.mjs file /abs/path/to/report.pdf
   node <skill_dir>/scripts/wxpush.mjs file /abs/path/to/photo.png --as image
   node <skill_dir>/scripts/wxpush.mjs file /abs/path/to/photo.png --as file   # 强制作为原图文件气泡发送
   node <skill_dir>/scripts/wxpush.mjs file /abs/path/to/report.pdf --caption "附带一条独立说明文字"
   ```
   若遇到客户端直连腾讯 CDN 失败，可加 `--via-server` 走服务端代传。

## 异常处理指引

- 返回 `code: "CONTEXT_TOKEN_EXPIRED"` / `"NO_CONTEXT_TOKEN"`：
  - 若 `queued_replay: true`，明确告知用户：**内容/文件已加密暂存，只需在手机微信给「微信ClawBot」发送 `/wxr`（不打扰大模型）或任意一个字，服务端将自动补发，无需重跑任务**；
  - 若 `queued_replay: false`，提醒用户在微信给「微信ClawBot」发 `/wxr` 或任意消息后重试。
- 返回 `code: "SESSION_EXPIRED"`：告知用户微信登录态已过期（`ret=-14`），需打开 mTLS 管理后台重新扫码续期。
