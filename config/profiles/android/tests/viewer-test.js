'use strict';
// Host-free contract of the browser viewer's input: runs viewer.html's script against a fake page
// and a fake share socket and decodes the scrcpy control messages it sends.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

// The page has one inline script: everything between its opening tag and the last closing tag.
const PAGE = fs.readFileSync(path.join(__dirname, '..', 'viewer.html'), 'utf8');
const SCRIPT_START = PAGE.indexOf('>', PAGE.toLowerCase().indexOf('<script')) + 1;
const SOURCE = PAGE.slice(SCRIPT_START, PAGE.toLowerCase().lastIndexOf('</script'));
const WIDTH = 1000, HEIGHT = 2000;
const DOWN = 0, UP = 1, MOVE = 2;

function viewer() {
  const listeners = {}, sent = [], timers = [];
  const target = name => ({ addEventListener(type, handler) { listeners[`${name}:${type}`] = handler; } });
  const canvas = Object.assign(target('canvas'), {
    width: 0, height: 0, getContext: () => ({ drawImage() {} }), focus() {}, setPointerCapture() {},
    getBoundingClientRect: () => ({ left: 0, top: 0, width: WIDTH, height: HEIGHT }),
  });
  class WebSocket { constructor() { this.readyState = 1; page.socket = this; } send(data) { sent.push(data); } }
  WebSocket.OPEN = 1;
  const page = {
    sent, listeners,
    document: Object.assign(target('document'), {
      hidden: false, getElementById: id => (id === 'screen' ? canvas : { textContent: '' }), querySelectorAll: () => [],
    }),
    location: { hash: '#secret', protocol: 'https:', host: 'viewer' },
    performance: { now: () => 0 }, TextEncoder, WebSocket, VideoDecoder: class { close() {} },
    setTimeout: run => (timers.push(run), run), clearTimeout: run => timers.includes(run) && timers.splice(timers.indexOf(run), 1),
  };
  page.window = Object.assign(target('window'), page);
  page.window.window = page.window;
  vm.runInNewContext(SOURCE, page.window);
  page.socket.onmessage({ data: JSON.stringify({ control: true }) });
  const header = new DataView(new ArrayBuffer(12));
  header.setUint8(0, 0x80); header.setUint32(4, WIDTH); header.setUint32(8, HEIGHT);
  page.socket.onmessage({ data: header.buffer });
  page.fire = (type, fields = {}, on = 'canvas') => listeners[`${on}:${type}`]({
    pointerType: 'mouse', pointerId: 1, button: 0, clientX: 0, clientY: 0, preventDefault() {}, ...fields,
  });
  page.runTimers = () => { while (timers.length) timers.shift()(); };
  page.touches = () => sent.splice(0).map(buffer => {
    const message = new DataView(buffer);
    assert.equal(message.getUint8(0), 2);
    return [Number(message.getBigInt64(2)), message.getUint8(1), message.getInt32(10), message.getInt32(14)];
  });
  return page;
}

test('a plain mouse drag is one generic finger', () => {
  const page = viewer();
  page.fire('pointerdown', { clientX: 100, clientY: 200 });
  page.fire('pointermove', { clientX: 150, clientY: 260 });
  page.fire('pointerup', { clientX: 160, clientY: 270 });
  assert.deepEqual(page.touches(), [[-2, DOWN, 100, 200], [-2, MOVE, 150, 260], [-2, UP, 160, 270]]);
});

test('Ctrl+drag adds the virtual finger mirrored through the screen centre, as scrcpy does', () => {
  const page = viewer();
  page.fire('pointerdown', { clientX: 400, clientY: 900, ctrlKey: true });
  page.fire('pointermove', { clientX: 300, clientY: 800 });
  page.fire('pointerup', { clientX: 300, clientY: 800 });
  assert.deepEqual(page.touches(), [
    [-2, DOWN, 400, 900], [-3, DOWN, 600, 1100], [-2, MOVE, 300, 800], [-3, MOVE, 700, 1200],
    [-2, UP, 300, 800], [-3, UP, 700, 1200]]);
});

test('touch pointers are distinct fingers that lift one by one', () => {
  const page = viewer();
  page.fire('pointerdown', { pointerType: 'touch', pointerId: 7, clientX: 100, clientY: 100 });
  page.fire('pointerdown', { pointerType: 'touch', pointerId: 9, clientX: 500, clientY: 500 });
  page.fire('pointermove', { pointerType: 'touch', pointerId: 9, clientX: 600, clientY: 700 });
  page.fire('pointerup', { pointerType: 'touch', pointerId: 7, clientX: 90, clientY: 90 });
  page.fire('pointerdown', { pointerType: 'touch', pointerId: 11, clientX: 300, clientY: 300 });
  page.fire('pointercancel', { pointerType: 'touch', pointerId: 9 });
  assert.deepEqual(page.touches(), [
    [0, DOWN, 100, 100], [1, DOWN, 500, 500], [1, MOVE, 600, 700], [0, UP, 90, 90],
    [0, DOWN, 300, 300], [1, UP, 600, 700]]);
});

test('leaving the page lifts every held finger', () => {
  for (const leave of [page => page.fire('blur', {}, 'window'),
    page => { page.document.hidden = true; page.fire('visibilitychange', {}, 'document'); }]) {
    const page = viewer();
    page.fire('pointerdown', { clientX: 400, clientY: 900, ctrlKey: true });
    page.fire('pointerdown', { pointerType: 'touch', pointerId: 5, clientX: 10, clientY: 20 });
    page.touches();
    leave(page);
    assert.deepEqual(page.touches().sort(), [[-2, UP, 400, 900], [-3, UP, 600, 1100], [0, UP, 10, 20]].sort());
  }
});

test('a mouse finger whose release was missed is lifted, never left stuck', () => {
  const page = viewer();
  page.fire('pointerdown', { clientX: 400, clientY: 900, ctrlKey: true });
  page.fire('pointerdown', { clientX: 100, clientY: 200 });
  page.fire('lostpointercapture');
  assert.deepEqual(page.touches(), [
    [-2, DOWN, 400, 900], [-3, DOWN, 600, 1100], [-2, UP, 400, 900], [-3, UP, 600, 1100],
    [-2, DOWN, 100, 200], [-2, UP, 100, 200]]);
});

test('the wheel scrolls one notch per 100 px or 3 lines, both axes', () => {
  const page = viewer();
  const scrolls = () => page.sent.splice(0).map(buffer => {
    const message = new DataView(buffer);
    assert.equal(message.getUint8(0), 3);
    // scrcpy carries notches in [-16, 16] as a signed 16-bit fraction of 16.
    return [message.getInt32(1), message.getInt32(5), message.getInt16(13) * 16 / 0x8000, message.getInt16(15) * 16 / 0x8000];
  });
  page.fire('wheel', { clientX: 10, clientY: 20, deltaMode: 0, deltaX: 0, deltaY: 100 });
  page.fire('wheel', { clientX: 10, clientY: 20, deltaMode: 1, deltaX: 6, deltaY: -9 });
  page.fire('wheel', { clientX: 10, clientY: 20, deltaMode: 0, deltaX: 0, deltaY: -5000 });
  const [pixel, line, fast] = scrolls().map(([x, y, h, v]) => [x, y, Math.round(h * 100) / 100, Math.round(v * 100) / 100]);
  assert.deepEqual(pixel, [10, 20, 0, -1]);
  assert.deepEqual(line, [10, 20, 2, 3]);
  assert.deepEqual(fast, [10, 20, 0, 16]);
});

test('Ctrl+wheel pinches two fingers around the pointer', () => {
  for (const [deltaY, zoomIn] of [[-100, true], [100, false]]) {
    const page = viewer();
    page.fire('wheel', { clientX: 500, clientY: 800, deltaMode: 0, deltaX: 0, deltaY, ctrlKey: true });
    page.runTimers();
    const touches = page.touches();
    const of = id => touches.filter(touch => touch[0] === id);
    const [first, second] = [of(-2), of(-3)];
    assert.equal(first.length + second.length, touches.length);
    for (const finger of [first, second]) {
      assert.deepEqual(finger.map(touch => touch[1]), [DOWN, ...finger.slice(1, -1).map(() => MOVE), UP]);
    }
    const span = index => Math.hypot(first[index][2] - second[index][2], first[index][3] - second[index][3]);
    for (const index of [0, first.length - 1]) {
      assert.deepEqual([(first[index][2] + second[index][2]) / 2, (first[index][3] + second[index][3]) / 2], [500, 800]);
    }
    assert.equal(span(first.length - 1) > span(0), zoomIn);
    assert.ok(Math.abs(span(first.length - 1) / span(0) - (zoomIn ? 1.25 : 0.8)) < 0.02);
  }
});
