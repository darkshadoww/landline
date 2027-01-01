import crypto from "node:crypto";
import http2 from "node:http2";

// Stateless APNs HTTP/2 push relay for Landline iOS.
// Stores zero device tokens, zero message content, and zero IP addresses.
// Locked to the configured Landline iOS bundle ID (APNS_BUNDLE_ID).

let cachedJWT = "";
let cachedJWTAt = 0;

function base64url(buf) {
  return Buffer.from(buf).toString("base64").replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function normalizeP8(raw) {
  const trimmed = (raw || "").trim();
  if (!trimmed) return "";
  if (trimmed.includes("BEGIN PRIVATE KEY")) return trimmed.replace(/\\n/g, "\n");
  try {
    const decoded = Buffer.from(trimmed, "base64").toString("utf8");
    if (decoded.includes("BEGIN PRIVATE KEY")) return decoded;
  } catch {}
  return trimmed;
}

function getAPNsJWT(keyID, teamID, p8) {
  const now = Math.floor(Date.now() / 1000);
  if (cachedJWT && now - cachedJWTAt < 2700) {
    return cachedJWT;
  }
  const header = base64url(JSON.stringify({ alg: "ES256", kid: keyID }));
  const claims = base64url(JSON.stringify({ iss: teamID, iat: now }));
  const input = `${header}.${claims}`;
  const sig = crypto.sign("sha256", Buffer.from(input), {
    key: p8,
    dsaEncoding: "ieee-p1363",
  });
  cachedJWT = `${input}.${base64url(sig)}`;
  cachedJWTAt = now;
  return cachedJWT;
}

function sendAPNs({ host, token, topic, jwt, priority, payload }) {
  return new Promise((resolve, reject) => {
    const client = http2.connect(`https://${host}`);
    let settled = false;
    const finish = (err, val) => {
      if (settled) return;
      settled = true;
      try { client.close(); } catch {}
      if (err) reject(err);
      else resolve(val);
    };

    const timer = setTimeout(() => finish(new Error("apns_timeout")), 9000);
    client.on("error", (err) => {
      clearTimeout(timer);
      finish(err);
    });

    const body = Buffer.from(JSON.stringify(payload), "utf8");
    const req = client.request({
      ":method": "POST",
      ":path": `/3/device/${token}`,
      authorization: `bearer ${jwt}`,
      "apns-topic": topic,
      "apns-push-type": "alert",
      "apns-priority": String(priority),
      "content-type": "application/json",
      "content-length": body.length,
    });

    let status = 0;
    let apnsID = "";
    const chunks = [];
    req.on("response", (headers) => {
      status = Number(headers[":status"] || 0);
      apnsID = String(headers["apns-id"] || "");
    });
    req.on("data", (chunk) => chunks.push(chunk));
    req.on("end", () => {
      clearTimeout(timer);
      const raw = Buffer.concat(chunks).toString("utf8");
      let reason = "";
      try {
        reason = JSON.parse(raw).reason || "";
      } catch {}
      finish(null, { status, apnsID, reason });
    });
    req.on("error", (err) => {
      clearTimeout(timer);
      finish(err);
    });
    req.end(body);
  });
}

const HEX_RE = /^[0-9a-fA-F]{32,256}$/;
const GATE_ID_RE = /^[a-zA-Z0-9_-]{1,80}$/;
const MAX_BODY_BYTES = 4096;

// Sliding-window in-memory abuse protection (per warm serverless instance).
// Bounds APNs flooding and fake-token spraying without breaking zero-config Landline clients.
const IP_WINDOW_MS = 60_000;
const IP_MAX_REQS = 30;
const TOKEN_WINDOW_MS = 60_000;
const TOKEN_MAX_REQS = 15;
const BAD_WINDOW_MS = 300_000;
const BAD_MAX_REQS = 5;
const MAX_BUCKETS = 2048;

const ipBuckets = new Map();
const tokenBuckets = new Map();
const badIpBuckets = new Map();

function getClientIP(req) {
  const fwd = String(req.headers?.["x-forwarded-for"] || "");
  if (fwd) {
    const first = fwd.split(",")[0].trim();
    if (first) return first;
  }
  return String(req.headers?.["x-real-ip"] || req.socket?.remoteAddress || "unknown");
}

function pruneMap(map, windowMs, now) {
  if (map.size <= MAX_BUCKETS) return;
  for (const [k, arr] of map) {
    const fresh = arr.filter((t) => now - t < windowMs);
    if (fresh.length === 0) map.delete(k);
    else map.set(k, fresh);
  }
}

function hitLimit(map, key, windowMs, maxCount, record = true) {
  const now = Date.now();
  pruneMap(map, windowMs, now);
  const prev = map.get(key) || [];
  const fresh = prev.filter((t) => now - t < windowMs);
  if (fresh.length >= maxCount) {
    map.set(key, fresh);
    return true;
  }
  if (record) {
    fresh.push(now);
    map.set(key, fresh);
  }
  return false;
}

function recordBadAttempt(ip) {
  const now = Date.now();
  pruneMap(badIpBuckets, BAD_WINDOW_MS, now);
  const prev = badIpBuckets.get(ip) || [];
  const fresh = prev.filter((t) => now - t < BAD_WINDOW_MS);
  fresh.push(now);
  badIpBuckets.set(ip, fresh);
}

function timingSafeMatch(a, b) {
  const ab = Buffer.from(a);
  const bb = Buffer.from(b);
  if (ab.length !== bb.length) return false;
  return crypto.timingSafeEqual(ab, bb);
}

export default async function handler(req, res) {
  res.setHeader("Cache-Control", "no-store");
  res.setHeader("X-Content-Type-Options", "nosniff");

  if (req.method !== "POST") {
    res.setHeader("Allow", "POST");
    res.status(405).json({ ok: false, error: "method_not_allowed" });
    return;
  }

  // Optional bearer auth when PUSH_RELAY_TOKEN is configured in env.
  const requiredToken = (process.env.PUSH_RELAY_TOKEN || "").trim();
  if (requiredToken) {
    const authHeader = String(req.headers?.authorization || "").trim();
    const supplied = authHeader.startsWith("Bearer ") ? authHeader.slice(7).trim() : "";
    if (!supplied || !timingSafeMatch(supplied, requiredToken)) {
      res.status(401).json({ ok: false, reason: "unauthorized" });
      return;
    }
  }

  const clientIP = getClientIP(req);
  if (hitLimit(badIpBuckets, clientIP, BAD_WINDOW_MS, BAD_MAX_REQS, false)) {
    res.setHeader("Retry-After", "300");
    res.status(429).json({ ok: false, reason: "rate_limited" });
    return;
  }
  if (hitLimit(ipBuckets, clientIP, IP_WINDOW_MS, IP_MAX_REQS, true)) {
    res.setHeader("Retry-After", "60");
    res.status(429).json({ ok: false, reason: "rate_limited" });
    return;
  }

  const keyID = (process.env.APNS_KEY_ID || "").trim();
  const teamID = (process.env.APNS_TEAM_ID || "").trim();
  const bundleID = (process.env.APNS_BUNDLE_ID || "app.landline.voice").trim();
  const p8 = normalizeP8(process.env.APNS_KEY_P8 || process.env.APNS_KEY_P8_BASE64 || "");
  if (!keyID || !teamID || !p8) {
    res.status(503).json({ ok: false, reason: "apns_not_configured" });
    return;
  }

  const input = typeof req.body === "object" && req.body && !Array.isArray(req.body) ? req.body : {};
  if (JSON.stringify(input).length > MAX_BODY_BYTES) {
    res.status(413).json({ ok: false, reason: "payload_too_large" });
    return;
  }

  const token = String(input.token || "").trim();
  const title = String(input.title || "").trim().slice(0, 120);
  const body = String(input.body || "").trim().slice(0, 500);
  const env = String(input.environment || "production").trim().toLowerCase();
  const deepLink = String(input.deep_link || "").trim();
  const gateID = String(input.gate_id || "").trim();
  const threadID = String(input.thread_id || "").trim().slice(0, 80);
  const priority = String(input.priority || "high").trim().toLowerCase();

  if (!HEX_RE.test(token) || token.length % 2 !== 0) {
    recordBadAttempt(clientIP);
    res.status(400).json({ ok: false, reason: "invalid_token" });
    return;
  }
  if (hitLimit(tokenBuckets, token.toLowerCase(), TOKEN_WINDOW_MS, TOKEN_MAX_REQS, true)) {
    res.setHeader("Retry-After", "60");
    res.status(429).json({ ok: false, reason: "token_rate_limited" });
    return;
  }
  if (!title || !body) {
    res.status(400).json({ ok: false, reason: "missing_title_or_body" });
    return;
  }
  if (deepLink && !deepLink.startsWith("landline://")) {
    res.status(400).json({ ok: false, reason: "invalid_deep_link" });
    return;
  }
  if (gateID && !GATE_ID_RE.test(gateID)) {
    res.status(400).json({ ok: false, reason: "invalid_gate_id" });
    return;
  }

  const host = env === "sandbox" ? "api.sandbox.push.apple.com" : "api.push.apple.com";
  const apnsPriority = priority === "low" ? 5 : 10;
  const interruptionLevel = (priority === "urgent" || priority === "max" || Boolean(gateID)) ? "time-sensitive" : "active";

  const payload = {
    aps: {
      alert: { title, body },
      sound: "default",
      "interruption-level": interruptionLevel,
    },
  };
  if (threadID) payload.aps["thread-id"] = threadID;
  if (gateID) {
    payload.aps.category = "BROWSER_GATE";
    payload.gate_id = gateID;
  }
  if (deepLink) {
    payload.deep_link = deepLink;
  }

  try {
    const jwt = getAPNsJWT(keyID, teamID, p8);
    const out = await sendAPNs({ host, token, topic: bundleID, jwt, priority: apnsPriority, payload });
    if (out.status === 200) {
      res.status(200).json({ ok: true, apns_id: out.apnsID });
      return;
    }
    if (out.status >= 400 && out.status < 500) {
      recordBadAttempt(clientIP);
    }
    res.status(out.status >= 400 && out.status < 600 ? out.status : 502).json({
      ok: false,
      status: out.status,
      reason: out.reason || "apns_rejected",
    });
  } catch (err) {
    res.status(502).json({ ok: false, reason: err?.message || "apns_error" });
  }
}
