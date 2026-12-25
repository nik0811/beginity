// CloudFront Functions (cloudfront-js-2.0) viewer-request handler validating
// media playback tokens at the edge. Token: "<exp>.<b64url(HMAC-SHA256(key, "hls:v1:<asset>:<exp>"))>"
// (internal/media/playback.go hlsToken). Configure the distribution so the
// cache key EXCLUDES the "t" query parameter and the origin is the private
// bucket via Origin Access Control. Store MEDIA_PLAYBACK_KEY in a CloudFront
// KeyValueStore, never inline in code.
// STATUS: reference implementation, not yet deployed or exercised at an edge.
import crypto from 'crypto';
import cf from 'cloudfront';

const kvs = cf.kvs();

export async function handler(event) {
  const req = event.request;
  const m = /^\/(hls|img)\/([0-9a-f-]{36})\//.exec(req.uri);
  const t = req.querystring.t && req.querystring.t.value;
  if (!m || !t) return deny();
  const dot = t.indexOf('.');
  const exp = parseInt(t.slice(0, dot), 10);
  if (dot < 1 || !(exp > Math.floor(Date.now() / 1000))) return deny();
  const key = await kvs.get('media_playback_key'); // base64
  const mac = crypto.createHmac('sha256', Buffer.from(key, 'base64'))
    .update('hls:v1:' + m[2] + ':' + exp).digest('base64url');
  if (mac.length !== t.length - dot - 1 || mac !== t.slice(dot + 1)) return deny();
  delete req.querystring.t; // keep the origin request (and cache key) token-free
  return req;
}

function deny() {
  return { statusCode: 404, statusDescription: 'Not Found' };
}
