#!/usr/bin/env python3
"""Run a command on a pseudo-terminal and answer its confirmation prompts.

Each prompt is answered only after it appears, so a parent command cannot
consume the answer meant for a child's own question. Every prompt is answered
yes except the live work question of a release update, which --live-work
answers no, or forbids: a forbidden question is answered no and fails the run.
The last stdout line is a JSON summary.
"""
import argparse
import json
import os
import pty
import sys

PROMPT = b'Proceed?'
LIVE_WORK = b'Interrupt live work for the release update?'


def drive(fd, transcript):
    pending, answered, questions = b'', 0, 0
    while True:
        try:
            data = os.read(fd, 4096)
        except OSError:
            break
        if not data:
            break
        transcript.write(data)
        transcript.flush()
        pending += data
        while PROMPT in pending:
            before, pending = pending.split(PROMPT, 1)
            if LIVE_WORK in before:
                questions += 1
                os.write(fd, b'n\n')
            else:
                os.write(fd, b'y\n')
            answered += 1
        # Keep enough to find a question split across reads.
        pending = pending[-4096:]
    return answered, questions


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--transcript', required=True)
    parser.add_argument('--live-work', choices=('no', 'forbid'), required=True)
    parser.add_argument('command', nargs='+')
    args = parser.parse_args()
    with open(args.transcript, 'ab') as transcript:
        pid, fd = pty.fork()
        if pid == 0:
            os.execvp(args.command[0], args.command)
        answered, questions = drive(fd, transcript)
    _, status = os.waitpid(pid, 0)
    code = os.waitstatus_to_exitcode(status)
    print(json.dumps({'answered': answered, 'live_work_questions': questions, 'exit_code': code}))
    if args.live_work == 'forbid' and questions:
        return 3
    return code


if __name__ == '__main__':
    sys.exit(main())
