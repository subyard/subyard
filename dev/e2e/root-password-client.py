#!/usr/bin/env python3
"""Run `yard init` through `yard rpc --root-password` and print how it ended.

Usage: root-password-client.py PASSWORD_FILE -- COMMAND [ARG...]
COMMAND starts the owner's stream, usually over SSH. The output is `ok` or the code of the
first refusal.
"""
import json
import struct
import subprocess
import sys


def main():
    source, separator, *command = sys.argv[1:]
    if separator != "--" or not command:
        sys.exit(__doc__)
    with open(source, "rb") as file:
        password = file.read()
    stream = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE)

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

    send("operation.plan", {"command": "init", "arguments": [], "exact": True, "stepSchema": 1})
    plan = read()
    if plan.get("error"):
        sys.exit(f"root password: {plan['error']['code']}: {plan['error']['message']}")
    plan = plan["result"]
    if plan.get("input") != {"kind": "root-password", "maxBytes": 511}:
        sys.exit(f"root password: the plan asks for {plan.get('input')}, privilege {plan['plan'].get('privilege')}")
    send("operation.execute", {"confirmed": True, "digest": plan["digest"], "inputBytes": len(password)})
    frame = read()
    if frame.get("event") != "input.ready":
        sys.exit(f"root password: the owner did not ask for the bytes: {frame}")
    stream.stdin.write(password)
    stream.stdin.flush()
    while frame["type"] != "response":
        frame = read()
    stream.wait()
    error = frame.get("error")
    if not error:
        print(frame["result"]["result"]["status"])
        return
    refusals = (error.get("data") or {}).get("refusals") or [{"code": error["code"]}]
    print(refusals[0]["code"])
    print(f"root password: {error['message']}", file=sys.stderr)


main()
