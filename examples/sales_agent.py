#!/usr/bin/env python3
"""Model tool loop for the restricted sales gateway. Read a task ticket from stdin."""

import argparse
import json
import os
import sys
import time
import urllib.request

from agent_tool import UnixHTTP


def tool(name, description, properties):
    return {
        "type": "function",
        "name": name,
        "description": description,
        "strict": True,
        "parameters": {
            "type": "object",
            "properties": properties,
            "required": list(properties),
            "additionalProperties": False,
        },
    }


TOOLS = [
    tool("describe_dataset", "Get the authorized dataset reference and schema.", {}),
    tool(
        "analyze_sales",
        "Execute Python in an offline sandbox. Read CSV from sys.stdin, sum signed "
        "integer amounts for Q2 and Q3. Print exactly one JSON object with integer keys rows, "
        "q2_fen, q3_fen. The server independently verifies totals and calculates growth_bps.",
        {
            "dataset_ref": {"type": "string"},
            "quarters": {"type": "array", "items": {"type": "string"}},
            "code": {"type": "string"},
        },
    ),
    tool("submit_for_review", "Submit the verified report to the assigned supervisor.", {}),
]
HINTS = {
    "INVALID_TOTALS": "Use csv.DictReader, integer sums and exactly rows, q2_fen, q3_fen.",
    "PROGRAM_FAILED": "Use only Python standard library and read sys.stdin to EOF.",
    "ANALYSIS_REQUIRED": "Run analyze_sales first.",
    "INVALID_ARGUMENTS": "Check the tool schema and the order Q2, Q3.",
}


def invoke(socket_path, ticket, call):
    conn = UnixHTTP(socket_path)
    conn.timeout = 155
    try:
        conn.request(
            "POST",
            f"/v1/tasks/{ticket['task_id']}/tools",
            json.dumps(call),
            {"Authorization": "Bearer " + ticket["token"], "Content-Type": "application/json"},
        )
        response = conn.getresponse()
        return response.status, json.load(response)
    finally:
        conn.close()


def model_turn(history):
    api = os.environ["AGENTBOX_MODEL_URL"].rstrip("/") + "/responses"
    key = os.environ["AGENTBOX_MODEL_KEY"]
    payload = {
        "model": os.environ["AGENTBOX_MODEL"],
        "input": history,
        "tools": TOOLS,
        "instructions": "Use the supplied tools in order. Call one tool per turn. "
        "Read the schema, run the analysis, fix rejected results, then submit for review.",
        "tool_choice": "required",
        "parallel_tool_calls": False,
        "store": False,
    }
    request = urllib.request.Request(
        api,
        data=json.dumps(payload).encode(),
        headers={
            "Authorization": "Bearer " + key,
            "Content-Type": "application/json",
            "User-Agent": "AgentBox/1.0",
        },
    )
    with urllib.request.urlopen(request, timeout=90) as response:
        return json.load(response)


def run(socket_path, ticket, prompt, brief=False):
    history = [{"role": "user", "content": prompt}]
    trace = []
    tokens = 0
    started = time.monotonic()
    sales = None
    for turn in range(1, 9):
        response = model_turn(history)
        tokens += (response.get("usage") or {}).get("total_tokens", 0)
        calls = [item for item in response["output"] if item["type"] == "function_call"]
        if len(calls) != 1:
            raise ValueError("expected exactly one tool call")
        item = calls[0]
        call = {
            "turn": turn,
            "index": 0,
            "tool_call_id": item["call_id"],
            "tool": item["name"],
            "arguments": json.loads(item["arguments"]),
        }
        status, result = invoke(socket_path, ticket, call)
        error = result.get("error")
        trace.append(
            {
                "tool": item["name"],
                "call_id": item["call_id"],
                "status": status,
                "operation_id": result.get("operation_id"),
                "error": error,
            }
        )
        if status == 200 and item["name"] == "analyze_sales":
            sales = result["result"]
        if status == 200 and item["name"] == "submit_for_review":
            return {
                "state": "pending",
                "task_id": ticket["task_id"],
                "trace": trace,
                "sales": sales,
                "digest": result["result"]["report_digest"],
                "tokens": tokens,
                "elapsed_seconds": round(time.monotonic() - started, 3),
            }
        if status >= 400:
            if error not in HINTS:
                break
            result = {"error": "failed"} if brief else {"error": error, "next_action": HINTS[error]}
        history.append(
            {
                "type": "function_call",
                "name": item["name"],
                "arguments": item["arguments"],
                "call_id": item["call_id"],
            }
        )
        history.append(
            {"type": "function_call_output", "call_id": item["call_id"], "output": json.dumps(result)}
        )
    return {
        "state": "incomplete",
        "trace": trace,
        "tokens": tokens,
        "elapsed_seconds": round(time.monotonic() - started, 3),
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--socket", default="/run/taskbox/tools.sock")
    parser.add_argument("--brief-errors", action="store_true")
    parser.add_argument("--prompt", default="汇总已授权区域的 Q2、Q3 销售额，计算环比，提交主管复核。")
    args = parser.parse_args()
    report = run(args.socket, json.load(sys.stdin), args.prompt, args.brief_errors)
    print(json.dumps(report, ensure_ascii=False, indent=2))
    sys.exit(0 if report["state"] == "pending" else 1)
