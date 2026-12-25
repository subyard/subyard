#!/usr/bin/env python3
"""Store one credential value through `yard rpc --protected-input`.

Usage: protected-input-client.py MODE VALUE_FILE LABEL ZONE CONSUMER -- COMMAND [ARG...]
COMMAND starts the owner's stream, usually over SSH. MODE is `store`, `cut-before` (the
connection ends with the last byte missing) or `cut-after` (it ends right after the last byte).
"""
import json
import struct
import subprocess
import sys


def main():
    mode, source, label, zone, consumer, separator, *command = sys.argv[1:]
    if mode not in ("store", "cut-before", "cut-after") or separator != "--" or not command:
        sys.exit(__doc__)
    with open(source, "rb") as file:
        value = file.read()
    stream = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE)

    def send(method, params):
        frame = json.dumps({"version": 1, "type": "request", "id": method, "operationId": "protected-input",
                            "method": method, "params": params}).encode()
        stream.stdin.write(struct.pack(">I", len(frame)) + frame)
        stream.stdin.flush()

    def read():
        header = stream.stdout.read(4)
        if len(header) != 4:
            sys.exit("protected input: the owner closed the stream")
        frame = json.loads(stream.stdout.read(struct.unpack(">I", header)[0]))
        if frame.get("error"):
            sys.exit(f"protected input: {frame['error']['code']}: {frame['error']['message']}")
        return frame

    send("operation.plan", {"command": "keys", "exact": True, "stepSchema": 1, "arguments": [
        "add", label, "--kind", "file", "--zone", zone, "--consumer", consumer]})
    plan = read()["result"]
    if not any(line.endswith(" can read the value") for line in plan["plan"]["consequences"]):
        sys.exit("protected input: the plan names no reader")
    send("operation.execute", {"confirmed": True, "digest": plan["digest"], "inputBytes": len(value)})
    if read().get("event") != "input.ready":
        sys.exit("protected input: the owner did not ask for the bytes")
    stream.stdin.write(value[:-1] if mode == "cut-before" else value)
    stream.stdin.flush()
    if mode != "store":
        stream.kill()  # SSH dies without a word, as on a lost network
        stream.wait()
        return
    status = read()["result"]["result"]["status"]
    if stream.wait() != 0 or status != "ok":
        sys.exit("protected input: the owner did not confirm the value")


main()
