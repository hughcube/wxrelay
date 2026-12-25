#!/usr/bin/env node
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

const PRIMARY_CONFIG_PATH = path.join(os.homedir(), ".config", "wxrelay", "config.json");
const FALLBACK_CONFIG_PATH = path.join(os.homedir(), ".config", "wx", "config.json");
const FIXED_PUSH_PREFIX = "p_9f3c7a1e8b4d2f60";
const IMAGE_EXTS = new Set([".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp"]);
const API_TIMEOUT_MS = 30_000;
const UPLOAD_TIMEOUT_MS = 120_000;

class PushError extends Error {
  constructor(code, message, extra = {}) {
    super(message);
    this.name = "PushError";
    this.code = code;
    this.extra = extra;
  }
}

function printUsage() {
  console.error(`Usage:
  node wxpush.mjs status [--config <path>]
  node wxpush.mjs text "<message>" [--config <path>]
  node wxpush.mjs text --stdin [--config <path>]
  node wxpush.mjs file <file_path> [--as auto|image|file] [--name <filename>] [--caption "<text>"] [--via-server] [--config <path>]
`);
}

function parseArgs(argv) {
  const args = argv.slice(2);
  const cmd = args.shift();
  const opts = { positional: [] };
  if (cmd === "--help" || cmd === "-h") {
    return { cmd: "", opts: { ...opts, help: true } };
  }
  let rawRest = false;
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (rawRest) {
      opts.positional.push(a);
      continue;
    }
    if (a === "--") {
      rawRest = true;
      continue;
    }
    if (a === "--config" && i + 1 < args.length) {
      opts.config = args[++i];
    } else if (a === "--as" && i + 1 < args.length) {
      opts.as = args[++i];
    } else if (a === "--name" && i + 1 < args.length) {
      opts.name = args[++i];
    } else if (a === "--caption" && i + 1 < args.length) {
      opts.caption = args[++i];
    } else if (a === "--stdin") {
      opts.stdin = true;
    } else if (a === "--via-server") {
      opts.viaServer = true;
    } else if ((a === "--help" || a === "-h") && (cmd !== "text" || opts.positional.length === 0)) {
      opts.help = true;
    } else {
      opts.positional.push(a);
    }
  }
  return { cmd, opts };
}

function resolvePushURL(baseOrPushUrl) {
  const cleaned = String(baseOrPushUrl).replace(/\/+$/, "");
  if (cleaned.endsWith("/" + FIXED_PUSH_PREFIX)) {
    return cleaned;
  }
  return `${cleaned}/${FIXED_PUSH_PREFIX}`;
}

function loadConfig(customPath) {
  const envBase = process.env.WX_BASE_URL || process.env.WXRELAY_BASE_URL || process.env.WXRELAY_PUSH_URL;
  const envKey = process.env.WX_PUSH_KEY || process.env.WXRELAY_PUSH_KEY;
  if (envBase && envKey) {
    return {
      push_url: resolvePushURL(envBase),
      push_key: envKey.trim(),
      direct_cdn: (process.env.WX_DIRECT_CDN ?? process.env.WXRELAY_DIRECT_CDN) !== "false",
    };
  }

  let cfgPath = customPath || process.env.WXRELAY_CONFIG || process.env.WX_CONFIG;
  if (!cfgPath) {
    cfgPath = fs.existsSync(PRIMARY_CONFIG_PATH) ? PRIMARY_CONFIG_PATH : FALLBACK_CONFIG_PATH;
  }
  if (!fs.existsSync(cfgPath)) {
    throw new PushError(
      "CONFIG_NOT_FOUND",
      `Config not found (${PRIMARY_CONFIG_PATH} or ${FALLBACK_CONFIG_PATH}). Please configure wxrelay credentials first.`
    );
  }
  let raw;
  try {
    raw = JSON.parse(fs.readFileSync(cfgPath, "utf-8"));
  } catch (err) {
    throw new PushError("CONFIG_INVALID", `Failed to parse wx config JSON: ${err.message}`);
  }
  const urlVal = raw.base_url || raw.push_url;
  const keyVal = raw.push_key || raw.key;
  if (!urlVal || !keyVal) {
    throw new PushError("CONFIG_INVALID", "Invalid wx config: base_url and push_key are required.");
  }
  return {
    push_url: resolvePushURL(urlVal),
    push_key: String(keyVal).trim(),
    direct_cdn: raw.direct_cdn !== false,
  };
}

async function readStdin() {
  const chunks = [];
  for await (const chunk of process.stdin) {
    chunks.push(chunk);
  }
  return Buffer.concat(chunks).toString("utf-8").trim();
}

async function fetchWithTimeout(url, options, timeoutMs, stage) {
  try {
    return await fetch(url, {
      ...options,
      signal: AbortSignal.timeout(timeoutMs),
    });
  } catch (err) {
    if (err && (err.name === "TimeoutError" || err.name === "AbortError")) {
      throw new PushError("TIMEOUT", `${stage} timed out after ${timeoutMs}ms`);
    }
    const detail = err?.cause?.message || err?.message || String(err);
    throw new PushError("NETWORK_ERROR", `${stage} network request failed: ${detail}`);
  }
}

async function apiJson(cfg, subPath, method, body) {
  const res = await fetchWithTimeout(
    `${cfg.push_url}/${subPath}`,
    {
      method,
      headers: {
        Authorization: `Bearer ${cfg.push_key}`,
        ...(body !== undefined ? { "Content-Type": "application/json" } : {}),
      },
      body: body !== undefined ? JSON.stringify(body) : undefined,
    },
    API_TIMEOUT_MS,
    `WxRelay ${subPath}`
  );
  const text = await res.text();
  let data;
  try {
    data = JSON.parse(text);
  } catch {
    data = { ok: false, code: `HTTP_${res.status}`, error: text.trim() || `HTTP ${res.status}` };
  }
  return { status: res.status, ok: res.ok, data };
}

function detectMediaType(filename, asType) {
  if (asType === "image") return 1;
  if (asType === "file") return 3;
  const ext = path.extname(filename).toLowerCase();
  return IMAGE_EXTS.has(ext) ? 1 : 3;
}

function encryptAesEcb(buf, keyBuf) {
  const cipher = crypto.createCipheriv("aes-128-ecb", keyBuf, null);
  return Buffer.concat([cipher.update(buf), cipher.final()]);
}

async function pushFileDirectCDN(cfg, filePath, filename, asType, caption) {
  const rawBuf = fs.readFileSync(filePath);
  if (rawBuf.length === 0) {
    throw new PushError("EMPTY_FILE", `Cannot push empty 0-byte file: ${filePath}`);
  }
  const mediaType = detectMediaType(filename, asType);
  const aesKey = crypto.randomBytes(16);
  const aesKeyHex = aesKey.toString("hex");
  const filekey = crypto.randomBytes(16).toString("hex");
  const rawMd5 = crypto.createHash("md5").update(rawBuf).digest("hex");
  const encrypted = encryptAesEcb(rawBuf, aesKey);

  const presign = await apiJson(cfg, "media/presign", "POST", {
    filekey,
    media_type: mediaType,
    rawsize: rawBuf.length,
    filesize: encrypted.length,
    rawfilemd5: rawMd5,
    aeskey: aesKeyHex,
    no_need_thumb: true,
  });
  if (!presign.ok || !presign.data || presign.data.ok !== true) {
    return presign;
  }
  if (!presign.data.upload_url) {
    throw new PushError("PRESIGN_INVALID", "media/presign returned ok without upload_url", {
      http_status: presign.status,
    });
  }

  let downloadParam = "";
  let lastErr = null;
  for (let attempt = 1; attempt <= 3; attempt++) {
    if (attempt > 1) {
      await new Promise((r) => setTimeout(r, (attempt - 1) * 750));
    }
    try {
      const cdnRes = await fetchWithTimeout(
        presign.data.upload_url,
        {
          method: "POST",
          headers: { "Content-Type": "application/octet-stream" },
          body: new Uint8Array(encrypted),
        },
        UPLOAD_TIMEOUT_MS,
        `WeChat CDN upload (attempt ${attempt}/3)`
      );
      const param =
        cdnRes.headers.get("x-encrypted-param") ||
        cdnRes.headers.get("x-encrypted-query-param") ||
        "";
      if (cdnRes.ok && param) {
        downloadParam = param;
        lastErr = null;
        break;
      }
      const errText = cdnRes.headers.get("x-error-message") || (await cdnRes.text());
      if (cdnRes.status >= 400 && cdnRes.status < 500 && cdnRes.status !== 429) {
        throw new PushError("CDN_UPLOAD_FAILED", `CDN upload failed HTTP ${cdnRes.status}: ${errText}`, {
          http_status: cdnRes.status,
        });
      }
      lastErr = new PushError(
        "CDN_UPLOAD_FAILED",
        cdnRes.ok
          ? `CDN upload attempt ${attempt}/3 missing x-encrypted-param header`
          : `CDN upload attempt ${attempt}/3 HTTP ${cdnRes.status}: ${errText}`,
        { http_status: cdnRes.status }
      );
    } catch (err) {
      if (err instanceof PushError && err.code === "CDN_UPLOAD_FAILED" && err.extra?.http_status >= 400 && err.extra?.http_status < 500 && err.extra?.http_status !== 429) {
        throw err;
      }
      lastErr = err;
    }
  }
  if (!downloadParam) {
    throw lastErr || new PushError("CDN_UPLOAD_FAILED", "CDN upload failed without download param");
  }

  const cdnMedia = {
    encrypt_query_param: downloadParam,
    aes_key: Buffer.from(aesKeyHex, "utf-8").toString("base64"),
    encrypt_type: 1,
  };

  const item =
    mediaType === 1
      ? { type: 2, image_item: { media: cdnMedia, mid_size: encrypted.length } }
      : {
          type: 4,
          file_item: {
            media: cdnMedia,
            file_name: filename,
            md5: rawMd5,
            len: String(rawBuf.length),
          },
        };

  return apiJson(cfg, "media/send", "POST", {
    summary: `文件: ${filename} (${rawBuf.length} bytes)`,
    caption: caption || "",
    items: [item],
  });
}

async function pushFileViaServer(cfg, filePath, filename, asType, caption) {
  const rawBuf = fs.readFileSync(filePath);
  if (rawBuf.length === 0) {
    throw new PushError("EMPTY_FILE", `Cannot push empty 0-byte file: ${filePath}`);
  }
  const form = new FormData();
  form.append("file", new Blob([rawBuf]), filename);
  form.append("filename", filename);
  if (asType) form.append("as_type", asType);
  if (caption) form.append("caption", caption);

  const res = await fetchWithTimeout(
    `${cfg.push_url}/file`,
    {
      method: "POST",
      headers: { Authorization: `Bearer ${cfg.push_key}` },
      body: form,
    },
    UPLOAD_TIMEOUT_MS,
    "WxRelay file upload"
  );
  const text = await res.text();
  let data;
  try {
    data = JSON.parse(text);
  } catch {
    data = { ok: false, code: `HTTP_${res.status}`, error: text.trim() || `HTTP ${res.status}` };
  }
  return { status: res.status, ok: res.ok, data };
}

function finalizeResult(action, res) {
  const succeeded = Boolean(res && res.ok && res.data && res.data.ok === true);
  if (succeeded) {
    console.log(JSON.stringify(res.data, null, 2));
    process.exit(0);
  }

  const raw = res && res.data && typeof res.data === "object" ? res.data : {};
  const httpStatus = res?.status ?? 0;
  const code = raw.code || (httpStatus ? `HTTP_${httpStatus}` : "SEND_FAILED");
  const errorMsg = raw.error || raw.message || raw.errmsg || `Request failed with HTTP ${httpStatus}`;
  const payload = {
    ...raw,
    ok: false,
    action,
    http_status: httpStatus,
    code,
    error: errorMsg,
  };
  console.log(JSON.stringify(payload, null, 2));
  const replayNote = payload.queued_replay ? " (queued_replay=true)" : "";
  console.error(`wxpush: ${action} failed [code=${code}, http=${httpStatus}] ${errorMsg}${replayNote}`);
  process.exit(1);
}

async function main() {
  const { cmd, opts } = parseArgs(process.argv);
  if (!cmd || opts.help) {
    printUsage();
    process.exit(opts.help ? 0 : 1);
  }

  const cfg = loadConfig(opts.config);

  if (cmd === "status") {
    const res = await apiJson(cfg, "status", "GET");
    finalizeResult("status", res);
  }

  if (cmd === "text") {
    const text = opts.stdin ? await readStdin() : opts.positional.join(" ");
    if (!text) {
      throw new PushError("INVALID_ARGS", "Message text is required.");
    }
    const res = await apiJson(cfg, "text", "POST", { text });
    finalizeResult("text", res);
  }

  if (cmd === "file") {
    const filePath = opts.positional[0];
    if (!filePath) {
      throw new PushError("INVALID_ARGS", "File path is required.");
    }
    if (!fs.existsSync(filePath)) {
      throw new PushError("FILE_NOT_FOUND", `File does not exist: ${filePath}`);
    }
    if (!fs.statSync(filePath).isFile()) {
      throw new PushError("NOT_A_FILE", `Path is not a regular file: ${filePath}`);
    }
    const filename = opts.name || path.basename(filePath);
    const useDirect = cfg.direct_cdn && !opts.viaServer;
    const res = useDirect
      ? await pushFileDirectCDN(cfg, filePath, filename, opts.as || "auto", opts.caption || "")
      : await pushFileViaServer(cfg, filePath, filename, opts.as || "auto", opts.caption || "");
    finalizeResult("file", res);
  }

  throw new PushError("INVALID_ARGS", `Unknown command: ${cmd}`);
}

main().catch((err) => {
  const code = err instanceof PushError ? err.code : "UNEXPECTED_ERROR";
  const message = err?.message || String(err);
  const extra = err instanceof PushError ? err.extra : {};
  const payload = {
    ok: false,
    code,
    error: message,
    ...extra,
  };
  console.log(JSON.stringify(payload, null, 2));
  console.error(`wxpush: failed [code=${code}] ${message}`);
  process.exit(1);
});
