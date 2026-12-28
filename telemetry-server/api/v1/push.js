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

export default async function handler(req, res) {
  if (req.method !== "POST") {
    res.status(405).json({ ok: false, error: "method_not_allowed" });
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

  const input = typeof req.body === "object" && req.body ? req.body : {};
  const token = String(input.token || "").trim();
  const title = String(input.title || "").trim().slice(0, 120);
  const body = String(input.body || "").trim().slice(0, 500);
  const env = String(input.environment || "production").trim().toLowerCase();
  const deepLink = String(input.deep_link || "").trim();
  const gateID = String(input.gate_id || "").trim();
  const threadID = String(input.thread_id || "").trim().slice(0, 80);
  const priority = String(input.priority || "high").trim().toLowerCase();

  if (!HEX_RE.test(token)) {
    res.status(400).json({ ok: false, reason: "invalid_token" });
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
    res.status(out.status >= 400 && out.status < 600 ? out.status : 502).json({
      ok: false,
      status: out.status,
      reason: out.reason || "apns_rejected",
    });
  } catch (err) {
    res.status(502).json({ ok: false, reason: err?.message || "apns_error" });
  }
}
