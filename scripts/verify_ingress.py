"""Verify ingress without calling Claude: expect the gateway's local HTTP 400.

Optionally compare a Tunnel hostname with Render, preserving suspect JSON fields
while forcing messages=[] so this probe never starts a model generation.
"""
import argparse
import json
import os
from pathlib import Path
import re
import sys
import urllib.error
import urllib.parse
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    # Never forward API credentials to an Access login or another hostname.
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def base_url(value):
    parsed = urllib.parse.urlsplit(value.strip())
    if (parsed.scheme not in ("http", "https") or not parsed.hostname
            or parsed.username or parsed.password or parsed.query or parsed.fragment
            or parsed.path not in ("", "/")):
        raise ValueError("Use a gateway origin URL without credentials, path, query or fragment")
    if parsed.scheme != "https" and parsed.hostname not in ("localhost", "127.0.0.1", "::1"):
        raise ValueError("Use HTTPS except for a local loopback test")
    return value.strip().rstrip("/")


def validation_payload(filename=None):
    data = {"model": "ingress-validation", "max_tokens": 1}
    if filename:
        with Path(filename).open("rb") as source:
            raw = source.read(8 * 1024 * 1024 + 1)
        if len(raw) > 8 * 1024 * 1024:
            raise ValueError("Payload file exceeds the 8 MiB probe limit")
        data = json.loads(raw)
        if not isinstance(data, dict):
            raise ValueError("Payload file must contain a JSON object")
    # Both supported handlers reject this before contacting an account/upstream.
    # Other fields (notably system and tools) remain available to WAF inspection.
    data["messages"] = []
    data["stream"] = False
    return json.dumps(data, ensure_ascii=False).encode("utf-8")


def probe(base, key, payload, endpoint, timeout):
    request = urllib.request.Request(base + endpoint, data=payload, headers={
        "Authorization": "Bearer " + key, "Content-Type": "application/json",
        "Accept": "application/json", "User-Agent": "claude2api-ingress-check/1",
    })
    try:
        response = urllib.request.build_opener(NoRedirect).open(request, timeout=timeout)
    except urllib.error.HTTPError as error:
        response = error
    except (OSError, ValueError):
        return {"status": "network_error", "message": "Connection failed or timed out; check DNS, TLS and connector"}
    try:
        with response:
            status, headers = response.status, response.headers
            body = response.read(65536)
    except OSError:
        return {"status": "network_error", "message": "Response read failed or timed out"}
    request_id = headers.get("X-Request-ID") or headers.get("request-id", "")
    result = {"http_status": status, "gateway_request_id_present": bool(request_id)}
    # Only bounded, validated correlation identifiers; never dump a body, URL,
    # redirect target, cookie, supplied prompt, or authentication header.
    ray = headers.get("CF-Ray", "")
    if re.fullmatch(r"[a-zA-Z0-9-]{1,80}", ray):
        result["cf_ray"] = ray
    try:
        document = json.loads(body)
    except (ValueError, UnicodeError):
        document = None
    content_type = headers.get("Content-Type", "").lower()
    is_json = "application/json" in content_type and isinstance(document, dict)
    if (status == 400 and request_id and is_json and document.get("error")
            and "messages 不能为空" in json.dumps(document, ensure_ascii=False)):
        result.update(status="ok", message="Gateway received the validation payload; no model generation requested")
    elif request_id and is_json:
        result.update(status="gateway_error", message="Gateway reached; check the API key or application logs")
    elif (headers.get("cf-mitigated", "") == "challenge"
          or (status in (403, 503) and ("text/html" in content_type or b"<html" in body[:1024].lower()))):
        result.update(status="edge_rejected", message="HTML rejection/challenge without gateway ID; inspect edge security events")
    elif 300 <= status < 400:
        result.update(status="redirect", message="Redirect blocked; check Cloudflare Access and the gateway hostname")
    else:
        result.update(status="unexpected", message="Expected local JSON 400 with a gateway request ID; check origin routing")
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", default=os.environ.get("GATEWAY_BASE_URL", ""))
    parser.add_argument("--compare-url", help="Optional Render origin for the same validation request")
    parser.add_argument("--payload", help="Optional original JSON request; messages is replaced with []")
    parser.add_argument("--endpoint", choices=("/v1/messages", "/v1/chat/completions"), default="/v1/messages")
    parser.add_argument("--timeout", type=int, default=30)
    args = parser.parse_args()
    key = os.environ.get("GATEWAY_API_KEY", "").strip()
    if not key:
        raise ValueError("Set GATEWAY_API_KEY to a gateway API key")
    if not 1 <= args.timeout <= 120:
        raise ValueError("timeout must be between 1 and 120 seconds")
    primary = base_url(args.base_url)
    comparison = base_url(args.compare_url) if args.compare_url else None
    payload = validation_payload(args.payload)
    result = probe(primary, key, payload, args.endpoint, args.timeout)
    print(json.dumps({"target": "primary", **result}, ensure_ascii=False))
    if comparison:
        other = probe(comparison, key, payload, args.endpoint, args.timeout)
        print(json.dumps({"target": "comparison", **other}, ensure_ascii=False))
    return 0 if result["status"] == "ok" else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError):
        # Configuration may contain secrets or a sensitive payload filename.
        print("FAIL: check gateway origin URL, GATEWAY_API_KEY, JSON payload file and timeout", file=sys.stderr)
        sys.exit(2)
