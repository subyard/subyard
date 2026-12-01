#!/usr/bin/env python3
"""Host-free desktop readiness and safe diagnostics; no Electron needed."""

from contextlib import contextmanager, redirect_stderr
import importlib.util
import io
import json
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
import tempfile
from threading import Thread
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from websocket import WebSocketTimeoutException


spec = importlib.util.spec_from_file_location('orca_desktop', Path(__file__).parent / 'e2e/orca-desktop.py')
desktop = importlib.util.module_from_spec(spec)
spec.loader.exec_module(desktop)


class Clock:
    def __init__(self):
        self.now = 0.0

    def monotonic(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


class Socket:
    """Only the transport is fake; exercise the driver's real CDP request handling."""
    def __init__(self, results):
        self.results = iter(results)
        self.calls = []
        self.closed = False

    def settimeout(self, seconds):
        assert seconds > 0

    def send(self, payload):
        self.calls.append(json.loads(payload))

    def recv(self):
        result = next(self.results)
        if result == 'closed':
            return ''
        if isinstance(result, Exception):
            raise result
        if 'method' in result or 'id' in result:
            return json.dumps(result)
        return json.dumps(dict(id=self.calls[-1]['id'], **result))

    def close(self):
        self.closed = True


@contextmanager
def endpoint(replies):
    """Real loopback HTTP discovery, with request-driven readiness instead of sleeps."""
    requests = []
    requested_timeouts = []
    real_urlopen = desktop.urllib.request.urlopen

    def urlopen(url, *, timeout):
        requested_timeouts.append(timeout)
        # Fake time bounds polling, never real I/O under CPU contention.
        return real_urlopen(url, timeout=30)

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_GET(self):
            requests.append(self.path)
            reply = replies[min(len(requests) - 1, len(replies) - 1)]
            if reply == 'drop':
                self.close_connection = True
                return
            if reply == 'page':
                reply = [dict(type='page', webSocketDebuggerUrl=page)]
            data = json.dumps(reply).encode()
            try:
                self.send_response(200)
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)
            except (BrokenPipeError, ConnectionResetError):
                pass

    with HTTPServer(('127.0.0.1', 0), Handler) as server:
        port = server.server_port
        page = f'ws://127.0.0.1:{port}/devtools/page/ABC-123'
        worker = Thread(target=server.serve_forever, kwargs=dict(poll_interval=0.01))
        worker.start()
        try:
            with tempfile.TemporaryDirectory(prefix='od-') as temporary:
                root = Path(temporary)
                log = root / 'desktop.log'
                log.write_text(f'DevTools listening on ws://127.0.0.1:{port}/devtools/browser/ABC\n')
                log.chmod(0o600)
                pairing = root / 'pairing'
                pairing.write_text('orca://pair?code=PRIVATE-PAIRING')
                pairing.chmod(0o600)
                args = SimpleNamespace(log=log, pairing_file=pairing, timeout=60,
                                       expected_repo_label='repo', expected_repo_path='/repo',
                                       requested_timeouts=requested_timeouts)
                with patch.object(desktop.urllib.request, 'urlopen', side_effect=urlopen):
                    yield args, page, requests
        finally:
            server.shutdown()
            worker.join()


class Desktop(unittest.TestCase):
    def setUp(self):
        self.clock = Clock()
        self.addCleanup(patch.stopall)
        patch.object(desktop, 'time', self.clock).start()

    def run_driver(self, args, socket=None, error=None):
        def connect(url, *, timeout, suppress_origin):
            self.assertRegex(url, r'^ws://127\.0\.0\.1:\d+/devtools/page/ABC-123$')
            self.assertGreater(timeout, 0)
            self.assertTrue(suppress_origin)
            if error is not None:
                raise error
            return socket

        output = io.StringIO()
        with patch.object(desktop, 'parse_args', return_value=args), \
                patch.dict('sys.modules', websocket=SimpleNamespace(create_connection=connect,
                            WebSocketTimeoutException=WebSocketTimeoutException)), \
                redirect_stderr(output):
            status = desktop.main()
        return status, output.getvalue()

    def test_waits_for_target_after_dropped_http_connection(self):
        # A listener alone, a worker, and an external page URL are not readiness.
        replies = ['drop', [dict(type='worker')],
                   [dict(type='page', webSocketDebuggerUrl='ws://foreign/devtools/page/ABC')], 'page']
        with endpoint(replies) as (args, page, requests):
            self.assertEqual(desktop.discover_page(args.log, 60), page)
            self.assertEqual(requests, ['/json/list'] * 4)
            self.assertAlmostEqual(self.clock.now, 0.3)

    def test_target_absent_and_invalid_response_name_endpoint_and_state(self):
        for reply, expected in (([], 'awaited=page-target-with-loopback-WebSocket'),
                                ({'private': 'PRIVATE-BODY'}, 'exception=ValueError')):
            with self.subTest(reply=reply), endpoint([reply]) as (args, page, _):
                self.clock.now = 0
                with self.assertRaises(desktop.StageFailure) as caught:
                    desktop.discover_page(args.log, 0.3)
                error = caught.exception
                self.assertEqual(error.stage, 'page-discovery')
                self.assertIn(page.split('/devtools/')[0].replace('ws:', 'http:') + '/json/list', error.summary)
                self.assertIn(expected, error.summary)
                self.assertNotIn('PRIVATE-BODY', error.summary)
                self.assertEqual(args.requested_timeouts[0], 0.3)

    def test_listener_not_open_reports_real_error(self):
        with endpoint(['page']) as (args, _, _), \
                patch.object(desktop.urllib.request, 'urlopen', side_effect=ConnectionRefusedError(111, 'Connection refused')):
            with self.assertRaises(desktop.StageFailure) as caught:
                desktop.discover_page(args.log, 0.3)
            self.assertIn('endpoint=http://127.0.0.1:', caught.exception.summary)
            self.assertIn('exception=ConnectionRefusedError message="[Errno 111] Connection refused"', caught.exception.summary)

    def test_missing_announcement_reports_the_waited_condition(self):
        with endpoint(['page']) as (args, _, _):
            args.log.write_text('PRIVATE-DESKTOP-LOG\n')
            with self.assertRaises(desktop.StageFailure) as caught:
                desktop.discover_page(args.log, 0.3)
            self.assertEqual(caught.exception.stage, 'devtools-discovery')
            self.assertEqual(caught.exception.summary, 'awaited=DevTools-listening-announcement')

    def test_http_timeout_uses_remaining_deadline(self):
        with endpoint(['page']) as (args, _, _), \
                patch.object(desktop.urllib.request, 'urlopen', side_effect=TimeoutError('timed out')) as request:
            with self.assertRaises(desktop.StageFailure) as caught:
                desktop.discover_page(args.log, 0.05)
            self.assertEqual(request.call_args.kwargs['timeout'], 0.05)
            self.assertIn('exception=TimeoutError message="timed out"', caught.exception.summary)

    def test_websocket_handshake_error_keeps_type_message_and_endpoint(self):
        with endpoint(['page']) as (args, page, _):
            status, output = self.run_driver(args, error=TimeoutError('timed out'))
            self.assertEqual(status, 1)
            self.assertIn('devtools-websocket failed', output)
            self.assertIn(f'endpoint={page} awaited=WebSocket-handshake', output)
            self.assertIn('exception=TimeoutError message="timed out"', output)

    def test_discovery_reads_remaining_once_before_request(self):
        with endpoint(['page']) as (args, _, _), \
                patch.object(self.clock, 'monotonic', side_effect=[0, 0.04, 0.06, 0.07]), \
                patch.object(desktop.urllib.request, 'urlopen', side_effect=TimeoutError('timed out')) as request:
            with self.assertRaises(desktop.StageFailure) as caught:
                desktop.discover_page(args.log, 0.05)
            self.assertEqual(caught.exception.stage, 'page-discovery')
            self.assertAlmostEqual(request.call_args.kwargs['timeout'], 0.01)
            self.assertEqual(request.call_count, 1)

    def test_dropped_websocket_reports_pending_command_and_closes(self):
        socket = Socket([dict(result={}), 'closed'])
        with endpoint(['page']) as (args, page, _):
            status, output = self.run_driver(args, socket)
            self.assertEqual(status, 1)
            self.assertIn('renderer-ready failed', output)
            self.assertIn(f'endpoint={page}', output)
            self.assertIn('awaited=Runtime.evaluate-response exception=ConnectionError', output)
            self.assertIn('DevTools WebSocket closed before command response', output)
            self.assertTrue(socket.closed)
            self.assertEqual([call['method'] for call in socket.calls], ['Inspector.enable', 'Runtime.evaluate'])

    def test_waits_for_api_after_context_and_global_object_are_ready(self):
        socket = Socket([
            dict(error=dict(code=-32000, message='PRIVATE-CDP-ERROR')),
            dict(result=dict(result={})),
            dict(result=dict(result=dict(objectId='global'))),
            dict(result=dict(result=dict(value=False))),
            dict(result=dict(result=dict(objectId='global'))),
            dict(result=dict(result=dict(value=True))),
        ])
        with patch.dict('sys.modules', websocket=SimpleNamespace(create_connection=lambda *a, **k: socket,
                        WebSocketTimeoutException=WebSocketTimeoutException)):
            cdp = desktop.CDP('ws://127.0.0.1:123/devtools/page/ABC', 60)
            self.assertEqual(desktop.wait_for_api(cdp, 60), 'global')
        self.assertAlmostEqual(self.clock.now, 0.3)
        self.assertEqual([call['method'] for call in socket.calls],
                         ['Runtime.evaluate'] * 3 + ['Runtime.callFunctionOn', 'Runtime.evaluate', 'Runtime.callFunctionOn'])

    def test_api_deadline_retains_last_command_error_without_payload(self):
        socket = Socket([dict(result={}), *[dict(error=dict(code=-32000, message='PRIVATE-CDP-ERROR'))] * 4])
        with endpoint(['page']) as (args, _, _):
            args.timeout = 0.3
            status, output = self.run_driver(args, socket)
            self.assertEqual(status, 1)
            self.assertIn('renderer-ready failed', output)
            self.assertIn('awaited=globalThis.api-object last=devtools-command method=Runtime.evaluate code=-32000', output)
            self.assertNotIn('PRIVATE-', output)
            self.assertTrue(socket.closed)

    def test_deadline_expiring_inside_cdp_retains_last_renderer_state(self):
        socket = Socket([dict(result={}), dict(result=dict(result={}))])
        send = socket.send

        def expire_on_second_evaluation(payload):
            send(payload)
            if len(socket.calls) == 3:
                self.clock.now = 0.3

        with endpoint(['page']) as (args, _, _), \
                patch.object(socket, 'send', side_effect=expire_on_second_evaluation):
            args.timeout = 0.3
            status, output = self.run_driver(args, socket)
            self.assertEqual(status, 1)
            self.assertIn('renderer-ready failed', output)
            self.assertIn('awaited=globalThis-objectId exception=TimeoutError message="DevTools deadline expired"', output)
            self.assertTrue(socket.closed)

    def test_websocket_timeout_preserves_last_renderer_error(self):
        self.assertFalse(issubclass(WebSocketTimeoutException, TimeoutError))
        socket = Socket([
            dict(result={}),
            dict(error=dict(code=-32000, message='PRIVATE-CDP-ERROR')),
            WebSocketTimeoutException('receive timed out'),
        ])
        with endpoint(['page']) as (args, _, _):
            status, output = self.run_driver(args, socket)
            self.assertEqual(status, 1)
            self.assertIn('renderer-ready failed', output)
            self.assertIn('last=devtools-command method=Runtime.evaluate code=-32000', output)
            self.assertIn('exception=TimeoutError message="WebSocketTimeoutException: receive timed out"', output)
            self.assertNotIn('PRIVATE-', output)
            self.assertTrue(socket.closed)

    def test_discarded_event_names_and_renderer_failure_survive_without_payloads(self):
        for event, terminal in (
            ('Inspector.targetCrashed', ['closed']),
            ('Inspector.detached', [dict(error=dict(code=-32000, message='PRIVATE-CDP-ERROR'))] * 4),
        ):
            with self.subTest(event=event), endpoint(['page']) as (args, _, _):
                self.clock.now = 0
                args.timeout = 0.3
                socket = Socket([
                    dict(result={}),
                    dict(method=event, params=dict(reason='PRIVATE-INSPECTOR-REASON')),
                    dict(method='Runtime.consoleAPICalled', params=dict(args=['PRIVATE-CONSOLE-PAYLOAD'])),
                    *terminal,
                ])
                status, output = self.run_driver(args, socket)
                self.assertEqual(status, 1)
                self.assertIn('renderer-ready failed', output)
                self.assertIn('last_discarded=Runtime.consoleAPICalled', output)
                self.assertIn(f'inspector_event={event}', output)
                self.assertNotIn('PRIVATE-', output)
                self.assertEqual(socket.calls[0]['method'], 'Inspector.enable')
                self.assertTrue(socket.closed)

    def test_startup_error_without_endpoint_has_one_separator(self):
        with endpoint(['page']) as (args, _, _):
            args.pairing_file.unlink()
            status, output = self.run_driver(args)
            self.assertEqual(status, 1)
            self.assertTrue(output.startswith('orca-desktop: startup failed exception=FileNotFoundError '), output)

    def test_diagnostics_redact_pairing_and_handshake_headers_and_body(self):
        error = ValueError('orca://pair?code=PRIVATE-PAIRING PRIVATE-PAIRING -+-+- PRIVATE-HEADERS -+-+- PRIVATE-BODY')
        with endpoint(['page']) as (args, _, _):
            status, output = self.run_driver(args, error=error)
            self.assertEqual(status, 1)
            self.assertIn('exception=ValueError', output)
            self.assertIn('<redacted>', output)
            self.assertNotIn('PRIVATE-', output)


if __name__ == '__main__':
    unittest.main()
