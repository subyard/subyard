#!/usr/bin/env python3
"""Operator browser side of the Android web share lane.

Opens the printed link in headless Chromium over the DevTools protocol and gates on a first decoded
frame within 60 s and on input: at least 4 of 8 clicks on the page must change the device's focused
window and the page within 5 s, with a median click-to-frame time of at most 3 s. With --slow-input
(an emulator in a VM yard inside the runner VM, which does not accept UI input in time) one click
that changes the focused window and the page within 30 s is enough and latencies are logged only.
Scroll frame rates are logged only. The device side (Settings readiness, focus) is read through the
agent's lease adb.
"""
import argparse
import importlib.util
import json
from pathlib import Path
import re
import statistics
import subprocess
import sys
import tempfile
import time
import urllib.request
import xml.etree.ElementTree as ElementTree

import websocket

FIRST_FRAME_SECONDS = 60
TAPS, TAPS_DELIVERED, TAP_WINDOW_SECONDS, TAP_MEDIAN_SECONDS = 8, 4, 5, 3
READY_SECONDS, FOCUS_CHANGE_SECONDS, MEASURE_SECONDS = 180, 30, 1100
SETTINGS = 'com.android.settings'
ui_spec = importlib.util.spec_from_file_location('share_ui', Path(__file__).with_name('android-share-ui.py'))
share_ui = importlib.util.module_from_spec(ui_spec)
ui_spec.loader.exec_module(share_ui)
# A page-side digest of the shown frame, sampled every 16 ms; changes are page timestamps.
SAMPLER = '''(() => {
  const source = document.getElementById('screen'), sample = document.createElement('canvas');
  sample.width = 72; sample.height = 128;
  const context = sample.getContext('2d', { willReadFrequently: true });
  window.laneChanges = []; let last = null;
  setInterval(() => {
    context.drawImage(source, 0, 0, 72, 128);
    const data = context.getImageData(0, 10, 72, 112).data;
    let digest = 0;
    for (let i = 0; i < data.length; i += 4) digest = (digest * 31 + data[i] + data[i + 1] * 3 + data[i + 2] * 7) | 0;
    if (last !== null && digest !== last) window.laneChanges.push(performance.now());
    last = digest;
  }, 16);
})()'''


class Browser:
    def __init__(self, chromium, directory):
        log = Path(directory) / 'browser.log'
        with log.open('wb') as output:
            self.process = subprocess.Popen(
                [chromium, '--headless=new', '--no-sandbox', '--no-first-run', '--remote-debugging-port=0',
                 f'--user-data-dir={directory}', '--window-size=1000,1400', 'about:blank'],
                stdout=output, stderr=subprocess.STDOUT)
        port_file = Path(directory) / 'DevToolsActivePort'
        # The browser writes the port file once DevTools listens; the lane's outer timeout bounds a hang.
        while not port_file.exists() or not port_file.read_text().strip():
            if self.process.poll() is not None:
                tail = log.read_text(errors='replace').strip().splitlines()[-20:]
                raise RuntimeError(f'{chromium} exited with {self.process.returncode} before its DevTools '
                                   'endpoint started:\n' + '\n'.join(tail))
            time.sleep(0.1)
        port = port_file.read_text().split()[0]
        pages = json.load(urllib.request.urlopen(f'http://127.0.0.1:{port}/json', timeout=10))
        page = next(target for target in pages if target['type'] == 'page')
        self.socket = websocket.create_connection(page['webSocketDebuggerUrl'], timeout=60, suppress_origin=True)
        self.sequence = 0

    def call(self, method, **params):
        self.sequence += 1
        self.socket.send(json.dumps(dict(id=self.sequence, method=method, params=params)))
        while True:
            message = json.loads(self.socket.recv())
            if message.get('id') == self.sequence:
                if 'error' in message:
                    raise RuntimeError(f"{method}: {message['error']}")
                return message.get('result', {})

    def evaluate(self, expression):
        result = self.call('Runtime.evaluate', expression=expression, returnByValue=True)
        if 'exceptionDetails' in result:
            raise RuntimeError('page script failed: ' + str(result['exceptionDetails'])[:200])
        return result['result'].get('value')

    def stats(self):
        return json.loads(self.evaluate('JSON.stringify(window.subyardStats || {})') or '{}')

    def open(self, url):
        # A link that differs only in its fragment would not reload the page.
        self.call('Page.navigate', url='about:blank')
        self.call('Page.navigate', url=url)

    def click(self, x, y):
        for kind in ('mousePressed', 'mouseReleased'):
            self.call('Input.dispatchMouseEvent', type=kind, x=x, y=y, button='left', clickCount=1)

    def close(self):
        self.process.terminate()
        try:
            self.process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            self.process.kill()


def measure(args, result, browser):
    def shell(command, timeout=60, check=True):
        process = subprocess.run([args.adb, 'shell', command], capture_output=True, text=True, timeout=timeout)
        if check and process.returncode:
            raise RuntimeError(f'adb shell failed rc={process.returncode}: {process.stderr.strip()[:200]}')
        return process.stdout

    finish = time.monotonic() + MEASURE_SECONDS

    def focus(timeout=60):
        lines = re.findall(r'mCurrentFocus=.*', shell('dumpsys window', check=False, timeout=timeout))
        return ' '.join(match.group(0) for line in lines if (match := re.search(r'[\w.]+/[\w.$]+', line)))

    def ui_dump():
        return shell('uiautomator dump /data/local/tmp/share-ui.xml >/dev/null && cat /data/local/tmp/share-ui.xml',
                     timeout=90, check=False)

    anr_waits = []

    def settings_ready(home=None):
        deadline = min(time.monotonic() + READY_SECONDS, finish)
        launched, current = time.monotonic(), ''
        if home is None:
            shell('am start -S -W -a android.settings.SETTINGS', check=False, timeout=120)
        while time.monotonic() < deadline:
            try:
                if shell('getprop sys.boot_completed', check=False).strip() == '1':
                    current = focus()
                    if 'Application Not Responding' in shell('dumpsys window', check=False) and len(anr_waits) < 5:
                        button = share_ui.anr_wait_button(ui_dump())
                        if button:
                            shell(f'input tap {button[0]} {button[1]}', check=False)
                            anr_waits.append(round(time.monotonic() - finish + MEASURE_SECONDS, 1))
                            result['anr_waits'] = anr_waits
                            continue
                    wanted = (SETTINGS in current and not re.search(r'SubSettings|FallbackHome', current)
                              if home is None else current == home)
                    if wanted:
                        try:
                            entries = share_ui.clickable_entries(ui_dump(), width, height)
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
    width, height = (int(value) for value in re.findall(r'(\d+)x(\d+)', shell('wm size'))[-1])

    started = time.monotonic()
    browser.open(args.url)
    stats = {}
    while time.monotonic() < started + FIRST_FRAME_SECONDS:
        stats = browser.stats() or {}
        if stats.get('frames') or stats.get('state') in ('unsupported', 'refused', 'no-secret'):
            break
        time.sleep(0.1)
    result['page_state'] = stats.get('state')
    if not stats.get('frames'):
        raise RuntimeError(f'no decoded frame within {FIRST_FRAME_SECONDS}s (page state {stats.get("state")})')
    result['first_frame_s'] = round(time.monotonic() - started, 2)
    result['video'] = f"{stats['width']}x{stats['height']}"
    browser.evaluate(SAMPLER)
    home, _entry = settings_ready()

    # Logged only: alternating drags in the Settings list.
    page_start = browser.evaluate('performance.now()')
    scroll_start = time.monotonic()
    cx, top, bottom = width // 2, int(height * 0.3), int(height * 0.78)
    shell('; '.join([f'input swipe {cx} {bottom} {cx} {top} 900; input swipe {cx} {top} {cx} {bottom} 900'] * 4),
          timeout=180)
    seconds = time.monotonic() - scroll_start
    page_end = browser.evaluate('performance.now()')
    changes = browser.evaluate(f'window.laneChanges.filter(t => t >= {page_start} && t <= {page_end}).length')
    decoded = browser.stats()
    result['scroll_fps'] = round(changes / seconds, 1)
    result['decoder_fps_last'] = decoded.get('fps')

    taps_delivered, tap_window = (1, FOCUS_CHANGE_SECONDS) if args.slow_input else (TAPS_DELIVERED, TAP_WINDOW_SECONDS)
    latencies, delivered, attempts = [], 0, []
    result['attempts'] = attempts
    for _attempt in range(TAPS):
        if time.monotonic() > finish - READY_SECONDS:
            raise RuntimeError(f'the viewer used its {MEASURE_SECONDS}s before finishing {TAPS} clicks')
        before, (label, device_x, device_y) = settings_ready(home)
        box = json.loads(browser.evaluate('JSON.stringify(document.getElementById("screen").getBoundingClientRect())'))
        target = (box['left'] + device_x * box['width'] / width, box['top'] + device_y * box['height'] / height)
        moment = browser.evaluate('performance.now()')
        # The windows start before the click is dispatched.
        wait_until, focus_until = share_ui.click_deadlines(time.monotonic(), tap_window, FOCUS_CHANGE_SECONDS,
                                                           args.slow_input)
        browser.click(*target)
        changed = None
        while changed is None and time.monotonic() < wait_until:
            changed = browser.evaluate(f'window.laneChanges.find(t => t > {moment}) ?? null')
            time.sleep(0.02)
        latency = None if changed is None else (changed - moment) / 1000
        if latency is not None and latency > tap_window:
            latency = None  # a frame found after its window is not counted
        changed_focus, after = share_ui.focus_change(before, focus_until, focus, time.monotonic, time.sleep)
        reached = changed_focus is not None
        counted = reached and latency is not None
        delivered += counted
        if counted:
            latencies.append(latency)
        attempts.append(dict(entry=label, focus_before=before[:120], focus_after=after[:120], delivered=reached,
                             frame_ms=None if latency is None else round(latency * 1000)))
        shell('input keyevent BACK', check=False)
    result['clicks_delivered'] = delivered
    result['tap_latency_ms'] = [round(value * 1000) for value in latencies]
    if latencies:
        result['tap_latency_median_ms'] = round(statistics.median(latencies) * 1000)
    result['decode_errors'] = browser.stats().get('decodeErrors')
    if delivered < taps_delivered:
        raise RuntimeError(f'only {delivered} of {TAPS} clicks changed the focused device window and the page '
                           f'within {tap_window}s')
    if not args.slow_input and statistics.median(latencies) > TAP_MEDIAN_SECONDS:
        raise RuntimeError(f'median click-to-frame time {result["tap_latency_median_ms"]} ms exceeds {TAP_MEDIAN_SECONDS}s')

    # A link without the share secret is refused; the newest valid viewer then takes the share back.
    browser.open(args.url.split('#')[0] + '#not-the-secret')
    deadline = time.monotonic() + 15
    while (browser.stats() or {}).get('state') != 'refused':
        if time.monotonic() > deadline:
            raise RuntimeError('a link with a wrong secret was not refused')
        time.sleep(0.1)
    browser.open(args.url)
    deadline = time.monotonic() + FIRST_FRAME_SECONDS
    while not (browser.stats() or {}).get('frames'):
        if time.monotonic() > deadline:
            result['reopen_stats'] = browser.stats()
            result['reopen_device'] = shell('ps -A -o PID,ARGS | grep -i scrcpy; logcat -d -t 80 -s scrcpy:*',
                                            check=False)[-3000:]
            raise RuntimeError('a reopened link showed no frame')
        time.sleep(0.1)
    return True


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--chromium', required=True)
    parser.add_argument('--adb', required=True, help='an adb command bound to the shared lease')
    parser.add_argument('--slow-input', action='store_true',
                        help='require only that one click takes effect: the emulator runs in a nested VM yard')
    parser.add_argument('url', help='the link printed by android-broker share, on an owner loopback origin')
    args = parser.parse_args()
    result = dict(errors=[])
    browser = None
    try:
        # Helper processes of the browser may still write to its profile while it is removed.
        with tempfile.TemporaryDirectory(prefix='subyard-share-web.', ignore_cleanup_errors=True) as directory:
            browser = Browser(args.chromium, directory)
            try:
                passed = measure(args, result, browser)
            finally:
                browser.close()
    except Exception as exc:  # Report the partial numbers with the reason.
        result['errors'].append(repr(exc)[:300])
        print(f'android-share-web-viewer: {exc}', file=sys.stderr, flush=True)
        passed = False
    result['passed'] = passed
    print(json.dumps(result, sort_keys=True), flush=True)
    return 0 if passed else 1


if __name__ == '__main__':
    sys.exit(main())
