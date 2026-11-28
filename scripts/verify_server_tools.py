"""Check actual upstream execution of web search, web fetch and code execution."""
import argparse
import json
import os
import secrets
import sys
import urllib.error
import urllib.request

from verify_native import read_sse


def verify(kind, stream):
    base = os.environ.get("GATEWAY_BASE_URL", "").rstrip("/")
    key = os.environ.get("GATEWAY_API_KEY", "")
    model = os.environ.get("GATEWAY_MODEL", "")
    if not all((base, key, model)):
        raise RuntimeError("Set GATEWAY_BASE_URL, GATEWAY_API_KEY and GATEWAY_MODEL")
    a, b = secrets.randbelow(9000) + 1000, secrets.randbelow(9000) + 1000
    definitions = {
        "web_search": ("web_search_20250305", "Use web_search to find the official Python documentation. Summarize one result and cite the source."),
        "web_fetch": ("web_fetch_20250910", "Use web_fetch to fetch https://example.com and report the page title."),
        "code_execution": ("code_execution_20250825", f"Use the cloud code execution tool to run Python print({a} * {b}). Report the actual stdout. Do not calculate it without running the tool."),
    }
    version, prompt = definitions[kind]
    version = os.environ.get("GATEWAY_" + kind.upper() + "_TYPE", version)
    headers = {"x-api-key": key, "content-type": "application/json"}
    messages = [{"role": "user", "content": prompt}]
    payload = {"model": model, "max_tokens": 2048, "messages": messages, "tools": [{"type": version, "name": kind}], "stream": stream}
    session = ""
    blocks = []
    try:
        for _ in range(4):
            request = urllib.request.Request(base + "/v1/messages", json.dumps(payload).encode(), headers)
            with urllib.request.urlopen(request, timeout=300) as response:
                if response.headers.get("X-Tool-Protocol") != "native-web":
                    raise RuntimeError("Gateway is not in native-web mode")
                session = response.headers.get("X-Native-Session-ID", session)
                result = read_sse(response) if stream else json.load(response)
            blocks.extend(result.get("content", []))
            if result.get("stop_reason") != "pause_turn":
                break
            messages.append({"role": "assistant", "content": result.get("content", [])})
            headers["X-Native-Session-ID"] = session
        else:
            raise RuntimeError("Cloud tool did not finish after four pause_turn continuations")
        if any(block.get("type") == "tool_use" for block in blocks):
            raise RuntimeError("Expected cloud execution but received a client tool call")
        calls = {block.get("id"): block for block in blocks if block.get("type") == "server_tool_use"}
        names = {kind}
        if kind == "code_execution":
            names.update(("bash_code_execution", "text_editor_code_execution"))
        target_ids = {call_id for call_id, block in calls.items() if block.get("name") in names}
        results = [block for block in blocks if block.get("tool_use_id") in target_ids and (block.get("type", "").endswith("_tool_result") or block.get("type") == "tool_result")]
        if not target_ids or not results:
            raise RuntimeError("No matching structured cloud call and result; accepting the configuration is not proof of execution")
        for block in results:
            content = block.get("content")
            if block.get("is_error") or (isinstance(content, dict) and content.get("error_code")):
                raise RuntimeError("Cloud tool returned a structured error")
            if not content:
                raise RuntimeError("Cloud tool result was empty")
        text = "".join(block.get("text", "") for block in blocks if block.get("type") == "text")
        if not text:
            raise RuntimeError("No final assistant answer after cloud tool execution")
        if kind == "code_execution" and str(a * b) not in json.dumps(results):
            raise RuntimeError("Expected calculation was not present in the actual cloud tool result")
        return {"tool": kind, "type": version, "stream": stream, "status": "passed", "server_calls": len(target_ids), "server_results": len(results)}
    finally:
        if session:
            try:
                request = urllib.request.Request(base + "/v1/native/sessions/" + session, headers=headers, method="DELETE")
                with urllib.request.urlopen(request, timeout=15):
                    pass
            except OSError:
                pass


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tool", choices=("all", "web_search", "web_fetch", "code_execution"), default="all")
    parser.add_argument("--stream", action="store_true")
    args = parser.parse_args()
    kinds = ("web_search", "web_fetch", "code_execution") if args.tool == "all" else (args.tool,)
    failed = False
    for kind in kinds:
        try:
            report = verify(kind, args.stream)
        except urllib.error.HTTPError as error:
            code = "upstream_error"
            try:
                code = json.loads(error.read(4096)).get("error", {}).get("type", code)
            except (ValueError, AttributeError):
                pass
            report = {"tool": kind, "status": "failed", "error": f"HTTP {error.code}: {code}"}
            failed = True
        except Exception as error:
            report = {"tool": kind, "status": "failed", "error": type(error).__name__ + ": " + str(error)[:200]}
            failed = True
        print(json.dumps(report, ensure_ascii=False))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
