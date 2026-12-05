#!/usr/bin/env python3
"""Operator-laptop side of the Android share lane.

Runs the scrcpy command printed by `android-broker share --control` verbatim (plus window
placement and fps output) and observes its window on an Xvfb framebuffer (-fbdir). It gates on
a first frame within 60 s and on input delivery: at least 4 of 8 clicks in the window must change
the device's focused window. Each click waits until Settings is focused and a UI dump shows a
clickable entry, targets that entry, and then waits for the focus to change; a guest that never
becomes ready fails as not ready rather than as undelivered clicks. Click-to-frame latency and
scroll frame rates are logged only; a nested, software-rendered guest cannot sustain them on CI
hardware.
"""
import argparse
import json
import mmap
import os
import re
import shlex
import signal
import statistics
import struct
import subprocess
import sys
import threading
import time
import xml.etree.ElementTree as ElementTree
import zlib

FIRST_FRAME_SECONDS = 60
TAPS, TAPS_DELIVERED, TAP_WINDOW_SECONDS = 8, 4, 5
# A slow nested guest can take minutes before Settings accepts input. All waits share one deadline
# that leaves room for the failure capture below the lane's 1500 s limit.
READY_SECONDS, FOCUS_CHANGE_SECONDS, MEASURE_SECONDS = 180, 30, 1100
SETTINGS = 'com.android.settings'
# A slow guest can show "Application Not Responding" for System UI; the lane presses Wait a few times.
ANR_WAITS = 5
BOUNDS = re.compile(r'\[(\d+),(\d+)\]\[(\d+),(\d+)\]')


class Terminated(Exception):
    """The lane's timeout stopped the viewer; the partial result is still printed."""


def anr_wait_button(dump):
    """Centre of the Wait button of an "isn't responding" dialog, or None."""
    for node in ElementTree.fromstring(dump).iter('node'):
        if node.get('resource-id') == 'android:id/aerr_wait' or (node.get('clickable') == 'true'
                                                                  and (node.get('text') or '').lower() == 'wait'):
            if match := BOUNDS.fullmatch(node.get('bounds') or ''):
                left, top, right, bottom = (int(value) for value in match.groups())
                return (left + right) // 2, (top + bottom) // 2
    return None


def clickable_entries(dump, width, height):
    """Settings list rows that accept a click, as (label, centre_x, centre_y) in device pixels."""
    entries = []
    for node in ElementTree.fromstring(dump).iter('node'):
        if (node.get('package') != SETTINGS or node.get('clickable') != 'true' or node.get('enabled') != 'true'
                or 'search' in (node.get('resource-id') or '').lower()):
            continue
        match = BOUNDS.fullmatch(node.get('bounds') or '')
        if not match:
            continue
        left, top, right, bottom = (int(value) for value in match.groups())
        # A list row spans most of the width below the header and above the navigation bar.
        if right - left < width // 2 or not height * 0.25 <= (top + bottom) / 2 <= height * 0.85:
            continue
        label = next((child.get('text') for child in node.iter('node') if child.get('text')), '')
        entries.append((label, (left + right) // 2, (top + bottom) // 2))
    return entries


def run(args, timeout=60, check=True, env=None):
    result = subprocess.run(args, capture_output=True, text=True, timeout=timeout, env=env)
    if check and result.returncode:
        raise RuntimeError(f'{args[0]} {args[1:3]} failed rc={result.returncode}: {result.stderr.strip()[:300]}')
    return result.stdout


class Framebuffer:
    """Live Xvfb screen from its -fbdir XWD file, sampled by rows."""

    def __init__(self, path):
        self.file = open(path, 'rb')
        self.map = mmap.mmap(self.file.fileno(), 0, access=mmap.ACCESS_READ)
        header = struct.unpack('>25I', self.map[:100])
        self.offset = header[0] + header[19] * 12
        self.width, self.height = header[4], header[5]
        self.pixel, self.line = header[11] // 8, header[12]
        self.rows, self.left, self.right = [], 0, 0

    def region(self, x, y, width, height, rows=96):
        x, y = max(0, x), max(0, y)
        width, height = min(width, self.width - x), min(height, self.height - y)
        # Skip the device status bar (clock) and the bottom navigation edge.
        top, bottom = y + int(height * 0.08), y + int(height * 0.96)
        self.rows = [top + (bottom - top) * index // (rows - 1) for index in range(rows)]
        self.left, self.right = x * self.pixel, (x + width) * self.pixel

    def digest(self):
        value = 0
        for row in self.rows:
            base = self.offset + row * self.line
            value = zlib.crc32(self.map[base + self.left:base + self.right], value)
        return value


class Poller(threading.Thread):
    def __init__(self, framebuffer):
        super().__init__(daemon=True)
        self.framebuffer, self.changes, self.stopped = framebuffer, [], False
        self.last, self.started = framebuffer.digest(), time.monotonic()

    def run(self):
        while not self.stopped:
            value = self.framebuffer.digest()
            if value != self.last:
                self.changes.append(time.monotonic())
                self.last = value
            time.sleep(0.002)

    def wait_stable(self, quiet, limit):
        deadline = time.monotonic() + limit
        while time.monotonic() < deadline:
            if time.monotonic() - (self.changes[-1] if self.changes else self.started) >= quiet:
                return True
            time.sleep(0.05)
        return False

    def first_after(self, moment, limit):
        while time.monotonic() < moment + limit:
            if later := [value for value in self.changes[-200:] if value > moment]:
                return later[0]
            time.sleep(0.001)
        return None


class Output(threading.Thread):
    def __init__(self, stream, log):
        super().__init__(daemon=True)
        self.stream, self.log, self.lines = stream, log, []

    def run(self):
        for raw in iter(self.stream.readline, b''):
            line = raw.decode(errors='replace').rstrip()
            self.lines.append((time.monotonic(), line))
            self.log.write(line + '\n')
            self.log.flush()


def measure(args, result):
    # The printed command: ANDROID_ADB_SERVER_PORT=N scrcpy OPTIONS...
    words = shlex.split(args.viewer)
    port = words[0].removeprefix('ANDROID_ADB_SERVER_PORT=')
    if not port.isdigit() or words[1] != 'scrcpy':
        raise RuntimeError('unexpected viewer command shape')
    env = dict(os.environ, ANDROID_ADB_SERVER_PORT=port, ADB=args.adb, SDL_RENDER_DRIVER='software')
    serial = next(word.split('=', 1)[1] for word in words if word.startswith('--serial='))
    adb = [args.adb, '-s', serial]

    def shell(command, timeout=60, check=True):
        return run([*adb, 'shell', command], timeout=timeout, check=check, env=env)
    shell.adb, shell.env = adb, env

    finish = time.monotonic() + MEASURE_SECONDS

    def focus_lines():
        return re.findall(r'mCurrentFocus=.*', shell('dumpsys window', check=False))

    def focus():
        """The focused component, or '' for none; the window token changes when Settings is relaunched."""
        return ' '.join(match.group(0) for line in focus_lines() if (match := re.search(r'[\w.]+/[\w.$]+', line)))

    anr_waits = []

    def wait_on_anr():
        """Press Wait on a focused "Application Not Responding" dialog; True when one was pressed."""
        if len(anr_waits) >= ANR_WAITS or 'Application Not Responding' not in ' '.join(focus_lines()):
            return False
        try:
            button = anr_wait_button(ui_dump())
        except ElementTree.ParseError:
            button = None
        if button is None:
            return False
        shell(f'input tap {button[0]} {button[1]}', check=False)
        anr_waits.append(round(time.monotonic() - finish + MEASURE_SECONDS, 1))
        result['anr_waits'] = anr_waits
        return True

    def ui_dump():
        return shell('uiautomator dump /data/local/tmp/share-ui.xml >/dev/null && cat /data/local/tmp/share-ui.xml',
                     timeout=90, check=False)

    def settings_ready(home=None):
        """Wait until the Settings homepage is focused and lists a clickable entry.

        The first call launches the homepage itself and records it; later calls return to it."""
        deadline = min(time.monotonic() + READY_SECONDS, finish)
        launched, current = time.monotonic(), ''
        if home is None:
            shell('am start -S -W -a android.settings.SETTINGS', check=False, timeout=120)
        while time.monotonic() < deadline:
            try:
                if shell('getprop sys.boot_completed', check=False).strip() == '1':
                    if wait_on_anr():
                        time.sleep(1)
                        continue
                    current = focus()
                    if home is None:
                        wanted = SETTINGS in current and not re.search(r'SubSettings|FallbackHome', current)
                    else:
                        wanted = current == home
                    if wanted:
                        try:
                            entries = clickable_entries(ui_dump(), width, height)
                        except ElementTree.ParseError:
                            entries = []
                        if entries and focus() == current:
                            return current, entries[0]
                    elif SETTINGS in current:
                        shell('input keyevent BACK', check=False)
                    elif time.monotonic() - launched > 20:
                        shell('am start -W -a android.settings.SETTINGS', check=False, timeout=120)
                        launched = time.monotonic()
            except subprocess.TimeoutExpired:
                pass
            time.sleep(1)
        raise RuntimeError(f'Settings was not ready for input within {READY_SECONDS}s; focus: {current[:120]}')

    shell('svc power stayon true; settings put system screen_off_timeout 1800000; input keyevent WAKEUP; '
          'wm dismiss-keyguard; settings put global hide_error_dialogs 1', check=False)
    # An override size, printed last, is what UI dumps and input use.
    width, height = (int(value) for value in re.findall(r'(\d+)x(\d+)', shell('wm size'))[-1])
    command = ['stdbuf', '-oL', '-eL', args.scrcpy, *words[2:], '--print-fps', '--window-x=0', '--window-y=0']
    log = open(args.log, 'a')
    started = time.monotonic()
    process = subprocess.Popen(command, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                               stderr=subprocess.STDOUT, start_new_session=True)
    output = Output(process.stdout, log)
    output.start()
    try:
        window = None
        while time.monotonic() < started + FIRST_FRAME_SECONDS and process.poll() is None:
            found = subprocess.run(['xdotool', 'search', '--onlyvisible', '--class', 'scrcpy'],
                                   capture_output=True, text=True, env=env)
            if found.returncode == 0 and found.stdout.split():
                window = found.stdout.split()[0]
                break
            time.sleep(0.05)
        if window is None:
            raise RuntimeError(f'no scrcpy frame within {FIRST_FRAME_SECONDS}s (exit={process.poll()})')
        result['first_frame_s'] = round(time.monotonic() - started, 2)
        geometry = dict(re.findall(r'(\w+)=(\d+)', run(['xdotool', 'getwindowgeometry', '--shell', window], env=env)))
        x, y, w, h = (int(geometry[key]) for key in ('X', 'Y', 'WIDTH', 'HEIGHT'))
        result['window'] = f'{w}x{h}'
        framebuffer = Framebuffer(args.fb)
        framebuffer.region(x, y, w, h)
        poller = Poller(framebuffer)
        poller.start()
        # Boot completed and Settings ready for input before any measured input.
        home, _entry = settings_ready()

        # Logged only: alternating drags in the Settings list.
        scroll_start = time.monotonic()
        cx, top, bottom = width // 2, int(height * 0.3), int(height * 0.78)
        shell('; '.join([f'input swipe {cx} {bottom} {cx} {top} 900; input swipe {cx} {top} {cx} {bottom} 900'] * 4),
              timeout=180)
        scroll_end = time.monotonic()
        frames = [value for value in poller.changes if scroll_start <= value <= scroll_end]
        result['scroll_frames'] = len(frames)
        result['scroll_fps'] = round(len(frames) / (scroll_end - scroll_start), 1)
        printed = [int(match.group(1)) for moment, line in output.lines
                   if scroll_start <= moment <= scroll_end and (match := re.search(r'\b(\d+) fps', line))]
        result['scrcpy_fps_max'] = max(printed) if printed else None

        # A click opens a Settings entry: the device's focused window proves input arrived.
        latencies, delivered, attempts = [], 0, []
        result['attempts'] = attempts
        for _attempt in range(TAPS):
            if time.monotonic() > finish - READY_SECONDS:
                raise RuntimeError(f'the viewer used its {MEASURE_SECONDS}s before finishing {TAPS} clicks')
            before, (label, device_x, device_y) = settings_ready(home)
            target = (x + device_x * w // width, y + device_y * h // height)
            run(['xdotool', 'mousemove', str(target[0]), str(target[1])], env=env)
            moment = time.monotonic()
            run(['xdotool', 'click', '1'], env=env)
            changed = poller.first_after(moment, TAP_WINDOW_SECONDS)
            if changed is not None:
                latencies.append(changed - moment)
            # Only another focused component counts; no focus while a window opens is not delivery.
            after, deadline, reached = before, moment + FOCUS_CHANGE_SECONDS, False
            while not reached and time.monotonic() < deadline:
                time.sleep(0.5)
                try:
                    after = focus()
                except subprocess.TimeoutExpired:
                    continue
                reached = bool(after) and after != before
            delivered += reached
            attempts.append(dict(entry=label, focus_before=before[:120], focus_after=after[:120],
                                 delivered=reached, seconds=round(time.monotonic() - moment, 1)))
            # Back to the homepage for the next attempt; settings_ready relaunches it when needed.
            shell('input keyevent BACK', check=False)
        poller.stopped = True
        result['clicks_delivered'] = delivered
        result['tap_latency_ms'] = [round(value * 1000) for value in latencies]
        if latencies:
            result['tap_latency_median_ms'] = round(statistics.median(latencies) * 1000)
        if delivered < TAPS_DELIVERED:
            raise RuntimeError(f'only {delivered} of {TAPS} clicks changed the focused device window')
        return True
    except Terminated:
        raise
    except Exception:
        capture(args, shell, result)
        raise
    finally:
        if process.poll() is None:
            os.killpg(process.pid, signal.SIGTERM)
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                os.killpg(process.pid, signal.SIGKILL)
                process.wait()
        output.join(timeout=5)
        result['scrcpy_warnings'] = [line for _, line in output.lines if 'ERROR' in line or 'WARN' in line][-5:]
        log.close()


def capture(args, shell, result):
    """What the device showed when the lane failed: the focus and clickable entries in the result,
    and the UI dump and a screenshot next to the viewer log."""
    directory = os.path.dirname(os.path.abspath(args.log))
    try:
        result['failure_focus'] = ' '.join(re.findall(r'mCurrentFocus=.*', shell('dumpsys window', check=False)))[:200]
        dump = shell('uiautomator dump /data/local/tmp/share-ui.xml >/dev/null && cat /data/local/tmp/share-ui.xml',
                     timeout=60, check=False)
        with open(os.path.join(directory, 'share-ui.xml'), 'w') as output:
            output.write(dump)
        try:
            result['failure_clickable'] = [
                f"{node.get('text') or node.get('content-desc') or node.get('resource-id')} {node.get('bounds')}"
                for node in ElementTree.fromstring(dump).iter('node') if node.get('clickable') == 'true'][:20]
        except ElementTree.ParseError:
            result['failure_clickable'] = ['unparsable UI dump: ' + dump[:120]]
        screenshot = subprocess.run([*shell.adb, 'exec-out', 'screencap', '-p'], capture_output=True, timeout=60,
                                    env=shell.env)
        with open(os.path.join(directory, 'share-screen.png'), 'wb') as output:
            output.write(screenshot.stdout)
    except Exception as exc:  # The original failure stays the reported one.
        result['failure_capture_error'] = repr(exc)[:200]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--adb', required=True)
    parser.add_argument('--scrcpy', required=True)
    parser.add_argument('--fb', required=True)
    parser.add_argument('--log', required=True)
    parser.add_argument('viewer', help='the viewer command printed by android-broker share')
    args = parser.parse_args()
    result = dict(errors=[])

    def terminated(_signum, _frame):
        raise Terminated('terminated by the lane timeout')
    signal.signal(signal.SIGTERM, terminated)
    try:
        passed = measure(args, result)
    except Exception as exc:  # Report the partial numbers with the reason.
        result['errors'].append(repr(exc)[:300])
        passed = False
    result['passed'] = passed
    print(json.dumps(result, sort_keys=True), flush=True)
    return 0 if passed else 1


if __name__ == '__main__':
    sys.exit(main())
