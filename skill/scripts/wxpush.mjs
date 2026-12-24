#!/usr/bin/env node
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

const DEFAULT_CONFIG_PATH = path.join(os.homedir(), ".config", "wxrelay", "config.json");
const FIXED_PUSH_PREFIX = "p_9f3c7a1e8b4d2f60";
const IMAGE_EXTS = new Set([".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp"]);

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
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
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
    } else if (a === "--help" || a === "-h") {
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
  const cfgPath = customPath || process.env.WXRELAY_CONFIG || DEFAULT_CONFIG_PATH;
  const envBase = process.env.WXRELAY_BASE_URL || process.env.WXRELAY_PUSH_URL;
  const envKey = process.env.WXRELAY_PUSH_KEY;
  if (envBase && envKey) {
    return {
      push_url: resolvePushURL(envBase),
      push_key: envKey.trim(),
      direct_cdn: process.env.WXRELAY_DIRECT_CDN !== "false",
    };
  }
  if (!fs.existsSync(cfgPath)) {
    throw new Error(`Config not found: ${cfgPath}. Please create it from config.example.json.`);
  }
  const raw = JSON.parse(fs.readFileSync(cfgPath, "utf-8"));
  const urlVal = raw.base_url || raw.push_url;
  if (!urlVal || !raw.push_key) {
    throw new Error(`Invalid config in ${cfgPath}: base_url and push_key are required.`);
  }
  return {
    push_url: resolvePushURL(urlVal),
    push_key: String(raw.push_key).trim(),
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

async function apiJson(cfg, subPath, method, body) {
  const res = await fetch(`${cfg.push_url}/${subPath}`, {
    method,
    headers: {
      Authorization: `Bearer ${cfg.push_key}`,
      ...(body !== undefined ? { "Content-Type": "application/json" } : {}),
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  let data;
  try {
    data = JSON.parse(text);
  } catch {
    data = { raw: text };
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
  const mediaType = detectMediaType(filename, asType);
  const aesKey = crypto.randomBytes(16);
  const aesKeyHex = aesKey.toString("hex");
  const filekey = crypto.randomBytes(16).toString("hex");
  const rawMd5 = crypto.createHash("md5").update(rawBuf).digest("hex");
  const encrypted = encryptAesEcb(rawBuf, aesKey);

  // 1. Presign upload URL via wxrelay (JSON signaling only, zero file bandwidth on relay)
  const presign = await apiJson(cfg, "media/presign", "POST", {
    filekey,
    media_type: mediaType,
    rawsize: rawBuf.length,
    filesize: encrypted.length,
    rawfilemd5: rawMd5,
    aeskey: aesKeyHex,
    no_need_thumb: true,
  });
  if (!presign.ok || !presign.data.ok || !presign.data.upload_url) {
    return presign;
  }

  // 2. Direct POST encrypted payload to Tencent CDN
  const cdnRes = await fetch(presign.data.upload_url, {
    method: "POST",
    headers: { "Content-Type": "application/octet-stream" },
    body: new Uint8Array(encrypted),
  });
  if (!cdnRes.ok) {
    const errText = cdnRes.headers.get("x-error-message") || (await cdnRes.text());
    throw new Error(`CDN upload failed HTTP ${cdnRes.status}: ${errText}`);
  }

  let downloadParam =
    cdnRes.headers.get("x-encrypted-param") ||
    cdnRes.headers.get("x-encrypted-query-param") ||
    presign.data.upload_param ||
    "";
  if (!downloadParam && presign.data.upload_full_url) {
    downloadParam = new URL(presign.data.upload_full_url).searchParams.get("encrypted_query_param") || "";
  }
  if (!downloadParam) {
    throw new Error("CDN upload response missing x-encrypted-param header");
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

  // 3. Instruct wxrelay to deliver message item with cached context_token
  return apiJson(cfg, "media/send", "POST", {
    summary: `文件: ${filename} (${rawBuf.length} bytes)`,
    caption: caption || "",
    items: [item],
  });
}

async function pushFileViaServer(cfg, filePath, filename, asType, caption) {
  const rawBuf = fs.readFileSync(filePath);
  const form = new FormData();
  form.append("file", new Blob([rawBuf]), filename);
  form.append("filename", filename);
  if (asType) form.append("as_type", asType);
  if (caption) form.append("caption", caption);

  const res = await fetch(`${cfg.push_url}/file`, {
    method: "POST",
    headers: { Authorization: `Bearer ${cfg.push_key}` },
    body: form,
  });
  const text = await res.text();
  let data;
  try {
    data = JSON.parse(text);
  } catch {
    data = { raw: text };
  }
  return { status: res.status, ok: res.ok, data };
}

async function main() {
  const { cmd, opts } = parseArgs(process.argv);
  if (!cmd || opts.help) {
    printUsage();
    process.exit(cmd ? 0 : 1);
  }

  const cfg = loadConfig(opts.config);

  if (cmd === "status") {
    const res = await apiJson(cfg, "status", "GET");
    console.log(JSON.stringify(res.data, null, 2));
    process.exit(res.ok && res.data.ok ? 0 : 1);
  }

  if (cmd === "text") {
    const text = opts.stdin ? await readStdin() : opts.positional.join(" ");
    if (!text) {
      throw new Error("Message text is required.");
    }
    const res = await apiJson(cfg, "text", "POST", { text });
    console.log(JSON.stringify(res.data, null, 2));
    process.exit(res.ok && res.data.ok ? 0 : 1);
  }

  if (cmd === "file") {
    const filePath = opts.positional[0];
    if (!filePath) {
      throw new Error("File path is required.");
    }
    if (!fs.existsSync(filePath)) {
      throw new Error(`File does not exist: ${filePath}`);
    }
    const filename = opts.name || path.basename(filePath);
    const useDirect = cfg.direct_cdn && !opts.viaServer;
    const res = useDirect
      ? await pushFileDirectCDN(cfg, filePath, filename, opts.as || "auto", opts.caption || "")
      : await pushFileViaServer(cfg, filePath, filename, opts.as || "auto", opts.caption || "");
    console.log(JSON.stringify(res.data, null, 2));
    process.exit(res.ok && res.data.ok ? 0 : 1);
  }

  printUsage();
  process.exit(1);
}

main().catch((err) => {
  console.error(JSON.stringify({ ok: false, error: err.message }));
  process.exit(1);
});
