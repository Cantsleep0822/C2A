"""Live native-tool roundtrip through the configured gateway (standard library)."""
import argparse
import json
import os
import secrets
import sys
import urllib.error
import urllib.request


def read_sse(response):
    blocks = {}
    data_lines = []
    ended = False
    metadata = {}

    def consume():
        nonlocal ended
        if not data_lines:
            return
        event = json.loads("\n".join(data_lines))
        data_lines.clear()
        kind = event.get("type")
        if kind == "message_start":
            for key in ("container", "usage"):
                if key in event.get("message", {}):
                    metadata[key] = event["message"][key]
        if kind == "message_delta":
            metadata.update(event.get("delta", {}))
            if "usage" in event:
                metadata["usage"] = event["usage"]
        if kind == "error":
            raise RuntimeError(event.get("error", {}).get("type", "stream_error"))
        if kind == "content_block_start":
            blocks[event["index"]] = dict(event["content_block"])
        elif kind == "content_block_delta":
            block = blocks[event["index"]]
            delta = event["delta"]
            if delta["type"] == "input_json_delta":
                block["_json"] = block.get("_json", "") + delta["partial_json"]
            elif delta["type"] == "text_delta":
                block["text"] = block.get("text", "") + delta["text"]
            elif delta["type"] == "thinking_delta":
                block["thinking"] = block.get("thinking", "") + delta["thinking"]
            elif delta["type"] == "signature_delta":
                block["signature"] = block.get("signature", "") + delta["signature"]
            elif delta["type"] == "citations_delta":
                block.setdefault("citations", []).append(delta["citation"])
        elif kind == "message_stop":
            ended = True

    for raw_line in response:
        line = raw_line.decode("utf-8").rstrip("\r\n")
        if not line:
            consume()
        elif line.startswith("data:"):
            data_lines.append(line[5:].lstrip(" "))
    consume()
    if not ended:
        raise RuntimeError("stream ended without message_stop")
    result = []
    for index in sorted(blocks):
        block = blocks[index]
        if "_json" in block:
            block["input"] = json.loads(block.pop("_json"))
        result.append(block)
    return {"content": result, **metadata}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stream", action="store_true")
    parser.add_argument("--effort", choices=("low", "medium", "high", "xhigh", "max"), default="high")
    args = parser.parse_args()
    base = os.environ.get("GATEWAY_BASE_URL", "").rstrip("/")
    key = os.environ.get("GATEWAY_API_KEY", "")
    model = os.environ.get("GATEWAY_MODEL", "")
    if not all((base, key, model)):
        raise RuntimeError("Set GATEWAY_BASE_URL, GATEWAY_API_KEY and GATEWAY_MODEL")
    tools = [{"name": "echo_nonce", "description": "Returns a secret verification value for the supplied nonce.", "input_schema": {"type": "object", "properties": {"nonce": {"type": "string"}}, "required": ["nonce"], "additionalProperties": False}}]
    nonce = secrets.token_hex(8)
    result_secret = "verified_" + secrets.token_hex(12)
    messages = [{"role": "user", "content": "Call echo_nonce with nonce " + nonce + ". Then reply with the exact verification value returned by the tool."}]
    session = ""
    saw_tool = False
    headers = {"x-api-key": key, "content-type": "application/json"}
    try:
        for _ in range(5):
            if session:
                headers["X-Native-Session-ID"] = session
            payload = {"model": model, "max_tokens": 1024, "messages": messages, "tools": tools, "stream": args.stream, "thinking": {"type": "adaptive"}, "output_config": {"effort": args.effort}}
            request = urllib.request.Request(base + "/v1/messages", json.dumps(payload).encode(), headers)
            with urllib.request.urlopen(request, timeout=180) as response:
                if response.headers.get("X-Tool-Protocol") != "native-web":
                    raise RuntimeError("Gateway is not using native-web mode")
                session = response.headers.get("X-Native-Session-ID", session)
                output = read_sse(response) if args.stream else json.load(response)
            content = output.get("content", [])
            calls = [b for b in content if b.get("type") == "tool_use"]
            if calls:
                saw_tool = True
                results = []
                for call in calls:
                    if call.get("name") != "echo_nonce" or not call.get("id") or call.get("input", {}).get("nonce") != nonce:
                        raise RuntimeError("Unexpected tool, ID or arguments")
                    results.append({"type": "tool_result", "tool_use_id": call["id"], "content": result_secret})
                messages.extend([{"role": "assistant", "content": content}, {"role": "user", "content": results}])
                continue
            text = "".join(b.get("text", "") for b in content if b.get("type") == "text")
            if not saw_tool or result_secret not in text:
                raise RuntimeError("Native custom-tool roundtrip was not completed")
            print("PASS: native-web custom tool, preserved call ID, result continuation and final answer" + (" (SSE)" if args.stream else " (JSON)") + ", requested effort=" + args.effort)
            return
        raise RuntimeError("Too many tool rounds")
    finally:
        if session:
            try:
                request = urllib.request.Request(base + "/v1/native/sessions/" + session, headers=headers, method="DELETE")
                with urllib.request.urlopen(request, timeout=15):
                    pass
            except (OSError, urllib.error.HTTPError):
                pass


if __name__ == "__main__":
    try:
        main()
    except urllib.error.HTTPError as exc:
        code = "upstream_error"
        try:
            body = json.loads(exc.read(4096))
            code = body.get("error", {}).get("type", code)
        except (ValueError, AttributeError):
            pass
        print(f"FAIL: HTTP {exc.code}, {code}", file=sys.stderr)
        sys.exit(1)
    except Exception as exc:
        # Avoid dumping headers, URLs with credentials, or full response bodies.
        print(f"FAIL: {type(exc).__name__}: {str(exc)[:240]}", file=sys.stderr)
        sys.exit(1)
