#!/usr/bin/env python3
"""Run one yard command through `yard rpc --root-password` and print how it ended.

Usage: root-password-client.py PASSWORD_FILE YARD_COMMAND [ARG...] -- COMMAND [ARG...]
COMMAND starts the owner's stream, usually over SSH. The output is `ok`, the code of the refusal
of the operation, or `plan refused: CODE`. Every refusal explains itself on standard error.
"""
import json
import struct
import subprocess
import sys


def refusal(error):
    print(f"root password: {error['code']}: {error['message']}", file=sys.stderr)
    refusals = (error.get("data") or {}).get("refusals") or [error]
    return refusals[0]["code"]


def main():
    if "--" not in sys.argv[3:]:
        sys.exit(__doc__)
    end = sys.argv.index("--", 3)
    source, name, *arguments = sys.argv[1:end]
    with open(source, "rb") as file:
        password = file.read()
    stream = subprocess.Popen(sys.argv[end + 1:], stdin=subprocess.PIPE, stdout=subprocess.PIPE)

    def send(method, params):
        frame = json.dumps({"version": 1, "type": "request", "id": method, "operationId": "root-password",
                            "method": method, "params": params}).encode()
        stream.stdin.write(struct.pack(">I", len(frame)) + frame)
        stream.stdin.flush()

    def read():
        header = stream.stdout.read(4)
        if len(header) != 4:
            sys.exit("root password: the owner closed the stream")
        return json.loads(stream.stdout.read(struct.unpack(">I", header)[0]))

    send("operation.plan", {"command": name, "arguments": arguments, "exact": True, "stepSchema": 1})
    plan = read()
    if plan.get("error"):
        print("plan refused:", refusal(plan["error"]))
        return
    plan = plan["result"]
    if plan.get("input") != {"kind": "root-password", "maxBytes": 511}:
        sys.exit(f"root password: the plan asks for {plan.get('input')}, privilege {plan['plan'].get('privilege')}")
    send("operation.execute", {"confirmed": True, "digest": plan["digest"], "inputBytes": len(password)})
    frame = read()
    if frame.get("event") == "input.ready":
        stream.stdin.write(password)
        stream.stdin.flush()
    elif frame["type"] != "response":
        sys.exit(f"root password: the owner did not ask for the bytes: {frame}")
    while frame["type"] != "response":
        frame = read()
    stream.wait()
    print(refusal(frame["error"]) if frame.get("error") else frame["result"]["result"]["status"])


main()
