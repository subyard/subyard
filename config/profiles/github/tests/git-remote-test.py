#!/usr/bin/env python3
"""Native Git HTTP/SSH fixtures; no external host, credentials or managed repo."""
import base64
import http.server
import importlib.util
import json
import os
from pathlib import Path
import shlex
import shutil
import signal
import socket
import socketserver
import ssl
import subprocess
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[4]
spec = importlib.util.spec_from_file_location('wiring', Path(__file__).parents[1]/'git_wiring.py')
wiring = importlib.util.module_from_spec(spec)
spec.loader.exec_module(wiring)


class GitFixture(unittest.TestCase):
    credential_free = True

    @classmethod
    def setUpClass(cls):
        cls.temp = tempfile.TemporaryDirectory(prefix='subyard-github-native-', dir=None if cls.credential_free else '/tmp')
        cls.base = Path(cls.temp.name)
        cls.engine = cls.base/'client'
        subprocess.run(['go', 'build', '-o', str(cls.engine), './config/profiles/github/cmd/broker'], cwd=ROOT, check=True)

    @classmethod
    def tearDownClass(cls):
        cls.temp.cleanup()

    def setUp(self):
        self.work = self.base/str(len(list(self.base.iterdir())))
        self.home = self.work/'home'
        self.bin = self.work/'bin'
        self.bin.mkdir(parents=True)
        self.home.mkdir()
        self.env = {key: value for key, value in os.environ.items() if not key.startswith(('GIT_', 'GH_', 'GITHUB_', 'SUBYARD_GITHUB_'))}
        self.env.update(HOME=str(self.home), XDG_CONFIG_HOME=str(self.home/'.config'), GIT_CONFIG_NOSYSTEM='1',
                        PATH=str(self.bin)+':'+os.environ['PATH'], GIT_TERMINAL_PROMPT='0',
                        NO_PROXY='', no_proxy='',
                        GIT_AUTHOR_NAME='Fixture', GIT_AUTHOR_EMAIL='fixture@example.invalid',
                        GIT_COMMITTER_NAME='Fixture', GIT_COMMITTER_EMAIL='fixture@example.invalid')
        self.helper = self.bin/'git-remote-subyard-github'
        self.helper.write_text('#!/bin/sh\nexec '+shlex.quote(str(self.engine))+' _github-git-remote "$@"\n')
        self.helper.chmod(0o755)
        wiring.reconcile(self.home, 'broker-last' if self.credential_free else 'broker-first', 'apply')
        self.remotes = self.work/'repos'
        self.remote = self.remotes/'owner/repo.git'
        self.remote.parent.mkdir(parents=True)
        self.git('init', '--bare', '--initial-branch=main', '--object-format=sha1', self.remote)
        self.seed = self.work/'seed'
        self.git('init', '--initial-branch=main', '--object-format=sha1', self.seed)
        (self.seed/'file').write_text('one\n')
        self.git('add', 'file', cwd=self.seed)
        self.git('commit', '-qm', 'Initial fixture', cwd=self.seed)
        self.git('push', self.remote, 'main', cwd=self.seed)
        self.sshlog = self.work/'ssh.log'
        ssh = self.bin/'fixture-ssh'
        ssh.write_text('#!/usr/bin/env python3\nimport os,shlex,subprocess,sys\n'
                       'args=shlex.split(sys.argv[-1])\n'
                       'assert args[0] in ("git-upload-pack","git-receive-pack") and args[1].lstrip("/")=="owner/repo.git"\n'
                       'with open('+repr(str(self.sshlog))+',"a") as out: out.write(args[0]+"\\n")\n'
                       'raise SystemExit(subprocess.call([args[0],'+repr(str(self.remote))+']))\n')
        ssh.chmod(0o755)
        self.env.update(GIT_SSH_COMMAND=str(ssh), GIT_SSH_VARIANT='ssh')
        self.access = 'unavailable'
        self.broker_requests = []
        self.auth = []
        self.discovery_failure = False
        self.original_failure = False
        self.anonymous = False
        self.lose_push_response = False
        self.push_posts = 0
        self.legacy_available = True
        self.refused_repository = None
        self.token_expires_at = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(time.time() + 3600))
        if self.credential_free:
            self.anonymous = True
        else:
            self.start_broker(self.home)

    def start_broker(self, home):
        fixture = self
        class Broker(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_): pass
            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers.get('Content-Length', '0'))) or '{}')
                fixture.broker_requests.append(body)
                if self.path == '/token':
                    if not fixture.legacy_available:
                        self.send_error(503); return
                    if body.get('repository') and body['repository'] == fixture.refused_repository:
                        reason = b'GitHub App is not installed on the repository or the repository is unavailable'
                        self.send_response(404); self.send_header('Content-Length', str(len(reason))); self.end_headers(); self.wfile.write(reason)
                        return
                    payload = json.dumps(dict(token='synthetic-broker-token', expires_at=fixture.token_expires_at)).encode()
                    self.send_response(200); self.send_header('Content-Length', str(len(payload))); self.end_headers(); self.wfile.write(payload)
                    return
                response = dict(version=1, state=fixture.access)
                if fixture.access == 'available':
                    response['token'] = dict(token='synthetic-broker-token', expires_at=fixture.token_expires_at)
                payload = json.dumps(response).encode()
                self.send_response(200); self.send_header('Content-Length', str(len(payload))); self.end_headers(); self.wfile.write(payload)
        class UnixServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
            daemon_threads = True
        sock = home/'.local/share/subyard/github.sock'
        sock.parent.mkdir(parents=True)
        self.broker = UnixServer(str(sock), Broker)
        threading.Thread(target=self.broker.serve_forever, daemon=True).start()
        self.addCleanup(self.broker.server_close)
        self.addCleanup(self.broker.shutdown)

    def git(self, *args, cwd=None, expected=0, env=None):
        result = subprocess.run(['git', *map(str, args)], cwd=cwd, env=env or self.env, text=True,
                                capture_output=True, timeout=30)
        if expected is not None:
            diagnostics = result.stderr
            if result.returncode != expected and hasattr(self, 'native_ssh_server_log'):
                diagnostics += '\nFixture sshd evidence:\n'+'\n'.join(self.native_ssh_server_log.read_text().splitlines()[-32:])
            self.assertEqual(result.returncode, expected, diagnostics)
        return result

    def change(self, repo, value):
        (repo/'file').write_text(value+'\n')
        self.git('commit', '-qam', value, cwd=repo)

    def start_https(self):
        certificate = self.work/'cert.pem'
        key = self.work/'key.pem'
        subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                        '-subj', '/CN=github.com', '-keyout', str(key), '-out', str(certificate)],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(certificate, key)
        fixture = self
        class HTTPS(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_): pass
            def do_CONNECT(self):
                self.send_response(200); self.end_headers()
                self.connection = context.wrap_socket(self.connection, server_side=True)
                self.rfile = self.connection.makefile('rb')
                self.wfile = self.connection.makefile('wb')
                self.handle_one_request()
                self.close_connection = True
            def finish(self):
                super().finish()
                self.connection.close()
            def do_GET(self): self.backend()
            def do_POST(self): self.backend()
            def backend(self):
                if fixture.credential_free and 'Authorization' in self.headers:
                    self.send_error(400)
                    return
                authorization = self.headers.get('Authorization', '')
                if not authorization and not fixture.anonymous:
                    self.send_response(401); self.send_header('WWW-Authenticate', 'Basic realm="fixture"'); self.end_headers(); return
                decoded = base64.b64decode(authorization.split()[1]).decode() if authorization else ''
                fixture.auth.append(decoded)
                if fixture.original_failure and 'synthetic-broker-token' not in decoded:
                    self.send_response(403); self.end_headers(); return
                if fixture.discovery_failure and 'synthetic-broker-token' in decoded:
                    self.send_response(403); self.end_headers(); return
                path, _, query = self.path.partition('?')
                environment = dict(fixture.env, GIT_PROJECT_ROOT=str(fixture.remotes), GIT_HTTP_EXPORT_ALL='1',
                                   PATH_INFO=path, QUERY_STRING=query, REQUEST_METHOD=self.command,
                                   CONTENT_TYPE=self.headers.get('Content-Type', ''),
                                   HTTP_CONTENT_ENCODING=self.headers.get('Content-Encoding', ''), REMOTE_USER='fixture')
                # Like GitHub, honor the client's protocol request; v2 empties the stock helper's list.
                if self.headers.get('Git-Protocol'):
                    environment['GIT_PROTOCOL'] = self.headers['Git-Protocol']
                body = self.rfile.read(int(self.headers.get('Content-Length', '0')))
                environment['CONTENT_LENGTH'] = str(len(body))
                result = subprocess.run(['git', 'http-backend'], input=body, env=environment, capture_output=True, timeout=20)
                if self.command == 'POST' and path.endswith('/git-receive-pack'):
                    fixture.push_posts += 1
                    if fixture.lose_push_response:
                        self.close_connection = True
                        return
                headers, data = result.stdout.split(b'\r\n\r\n', 1)
                self.send_response(200)
                for header in headers.decode().splitlines():
                    name, value = header.split(':', 1)
                    if name.lower() != 'status': self.send_header(name, value.strip())
                self.send_header('Content-Length', str(len(data))); self.end_headers(); self.wfile.write(data)
        server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), HTTPS)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close); self.addCleanup(server.shutdown)
        self.git('config', '--global', 'http.proxy', 'http://127.0.0.1:'+str(server.server_port))
        self.git('config', '--global', 'http.sslVerify', 'false')
        self.git('config', '--global', 'protocol.version', '2')
        log = self.work/'credentials.log'
        if self.credential_free:
            return log
        credential = self.bin/'original-credential'
        credential.write_text('#!/usr/bin/env python3\nimport sys\ndata=sys.stdin.read()\n'
                              'with open('+repr(str(log))+',"a") as out: out.write(sys.argv[1]+" "+data.replace("\\n"," ")+"\\n")\n'
                              'if sys.argv[1]=="get": print("username=original\\npassword=original-password\\n")\n')
        credential.chmod(0o755)
        self.git('config', '--global', 'credential.helper', str(credential))
        return log

class NativeGitTest(GitFixture):
    credential_free = False

    def test_native_ssh_commands_options_hooks_and_no_replay(self):
        original = 'git@github.com:owner/repo.git'
        clone = self.work/'clone'
        self.git('clone', original, clone)
        self.assertEqual(self.git('config', '--get', 'remote.origin.url', cwd=clone).stdout.strip(), original)
        self.assertEqual((clone/'file').read_text(), 'one\n')
        hooklog = self.work/'hook.log'
        hook = clone/'.git/hooks/pre-push'
        hook.write_text('#!/bin/sh\nprintf "%s\\n" "$2" >> '+shlex.quote(str(hooklog))+'\n')
        hook.chmod(0o755)
        initial = self.git('rev-parse', 'HEAD', cwd=clone).stdout.strip()
        self.change(clone, 'two')
        self.git('push', '--atomic', 'origin', 'main', cwd=clone)
        self.assertEqual(hooklog.read_text().splitlines(), ['subyard-github::'+original])
        if self.broker_requests:
            self.assertEqual(self.broker_requests[-1]['operation'], 'push')
        self.assertEqual(self.sshlog.read_text().splitlines()[-2:], ['git-receive-pack']*2)
        current = self.git('rev-parse', 'HEAD', cwd=clone).stdout.strip()
        self.change(clone, 'lease')
        self.git('push', '--force-with-lease=refs/heads/main:'+initial, 'origin', 'main', cwd=clone, expected=1)
        self.git('push', '--force-with-lease=refs/heads/main:'+current, 'origin', 'main', cwd=clone)
        self.git('--git-dir='+str(self.remote), 'config', 'receive.advertisePushOptions', 'true')
        pushhook = self.remote/'hooks/pre-receive'
        pushlog = self.work/'push-options'
        pushhook.write_text("#!/bin/sh\ncat >/dev/null\nprintf '%s:%s\\n' \"$GIT_PUSH_OPTION_COUNT\" \"$GIT_PUSH_OPTION_0\" > "+shlex.quote(str(pushlog))+"\n")
        pushhook.chmod(0o755)
        self.change(clone, 'push option')
        self.git('push', '--push-option=fixture=value', 'origin', 'main', cwd=clone)
        self.assertEqual(pushlog.read_text(), '1:fixture=value\n')
        self.git('tag', 'fixture-tag', cwd=clone)
        self.git('push', 'origin', 'refs/tags/fixture-tag', cwd=clone)
        self.git('push', 'origin', ':refs/tags/fixture-tag', cwd=clone)
        self.git('fetch', self.remote, 'main', cwd=self.seed)
        self.git('reset', '--hard', 'FETCH_HEAD', cwd=self.seed)
        self.change(self.seed, 'three')
        self.git('push', self.remote, 'main', cwd=self.seed)
        self.git('pull', '--ff-only', cwd=clone)
        self.assertEqual((clone/'file').read_text(), 'three\n')
        self.assertIn('refs/heads/main', self.git('ls-remote', 'origin', cwd=clone).stdout)
        self.git('config', 'remote.origin.pushurl', 'ssh://git@github.com/owner/repo.git', cwd=clone)
        self.change(clone, 'partial')
        reject = self.remote/'hooks/update'
        reject.write_text('#!/bin/sh\n[ "$1" != refs/heads/reject ]\n');reject.chmod(0o755)
        before = self.git('--git-dir='+str(self.remote), 'rev-parse', 'main').stdout
        self.git('push', '--atomic', 'origin', 'main', 'HEAD:reject', cwd=clone, expected=1)
        self.assertEqual(self.git('--git-dir='+str(self.remote), 'rev-parse', 'main').stdout, before)
        count = self.sshlog.read_text().count('git-receive-pack')
        self.git('push', 'origin', 'main', 'HEAD:reject', cwd=clone, expected=1)
        self.assertEqual(self.sshlog.read_text().count('git-receive-pack')-count, 2)
        self.assertEqual(self.git('--git-dir='+str(self.remote), 'rev-parse', 'main').stdout,
                         self.git('rev-parse', 'HEAD', cwd=clone).stdout)
        self.assertEqual(self.git('config', '--get', 'remote.origin.pushurl', cwd=clone).stdout.strip(),
                         'ssh://git@github.com/owner/repo.git')
        self.git('clone', '--depth=1', original, self.work/'shallow')
        self.assertEqual(self.git('rev-parse', '--is-shallow-repository', cwd=self.work/'shallow').stdout, 'true\n')

    def test_cancellation_drains_native_descendants(self):
        childpid = self.work/'child.pid'
        ssh = self.bin/'fixture-ssh'
        ssh.write_text('#!/usr/bin/env python3\nimport pathlib,subprocess,time\nchild=subprocess.Popen(["python3","-c","import signal,time;signal.signal(signal.SIGTERM,signal.SIG_IGN);time.sleep(60)"])\npathlib.Path('+repr(str(childpid))+').write_text(str(child.pid))\ntime.sleep(60)\n')
        process = subprocess.Popen([str(self.engine), '_github-git-remote', 'origin', 'git@github.com:owner/repo.git'],
                                   env=self.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        process.stdin.write(b'capabilities\nlist\n'); process.stdin.flush()
        deadline = time.monotonic()+10
        while not childpid.exists() and time.monotonic() < deadline:
            time.sleep(0.01)
        self.assertTrue(childpid.exists())
        process.send_signal(signal.SIGTERM)
        process.communicate(timeout=5)
        self.assertNotEqual(process.returncode, 0)
        state = Path('/proc')/childpid.read_text()/'stat'
        if state.exists():
            self.assertIn(state.read_text().rsplit(')', 1)[1].split()[0], ('Z', 'X'))

    def test_broker_last_cancellation_does_not_request_broker(self):
        wiring.reconcile(self.home, 'broker-last', 'apply')
        self.test_cancellation_drains_native_descendants()
        self.assertEqual(self.broker_requests, [])

    def test_real_openssh_agent_config_worktree_and_submodules(self):
        wiring.reconcile(self.home, 'broker-last', 'apply')
        self.access = 'available'
        sshd = '/usr/sbin/sshd'
        self.assertTrue(Path(sshd).is_file(), 'native OpenSSH acceptance requires sshd')
        user = subprocess.check_output(['id', '-un'], text=True).strip()
        hostkey, identity = self.work/'host-key', self.work/'user-key'
        for key in (hostkey, identity):
            subprocess.run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', str(key)], check=True)
        dispatcher = self.bin/'ssh-service'
        dispatcher.write_text('#!/usr/bin/python3\nimport os,shlex,sys\nfrom pathlib import Path\n'
                              'args=shlex.split(os.environ["SSH_ORIGINAL_COMMAND"])\n'
                              'assert len(args)==2 and args[0] in ("git-upload-pack","git-receive-pack")\n'
                              'assert args[1].lstrip("/") in ("owner/repo.git","owner/sub.git")\n'
                              'with open('+repr(str(self.sshlog))+',"a") as out: out.write(args[0]+" "+args[1]+"\\n")\n'
                              'os.execvp(args[0],[args[0],str(Path('+repr(str(self.remotes))+')/args[1].lstrip("/"))])\n')
        dispatcher.chmod(0o755)
        authorized = self.work/'authorized_keys'
        authorized.write_text('restrict,command="'+str(dispatcher)+'" '+identity.with_suffix('.pub').read_text())
        authorized.chmod(0o600)
        with socket.socket() as reservation:
            reservation.bind(('127.0.0.1', 0)); port = reservation.getsockname()[1]
        server_config = self.work/'sshd_config'
        server_config.write_text(f'ListenAddress 127.0.0.1\nPort {port}\nHostKey {hostkey}\nPidFile {self.work}/sshd.pid\n'
                                 f'AuthorizedKeysFile {authorized}\nAllowUsers {user}\nUsePAM no\nPasswordAuthentication no\n'
                                 # StrictModes would reject /tmp as a parent. This
                                 # daemon uses only the protected generated key.
                                 f'StrictModes no\n'
                                 f'KbdInteractiveAuthentication no\nAuthenticationMethods publickey\nPermitUserRC no\n'
                                 f'SetEnv HOME={self.home} BASH_ENV=/dev/null ENV=/dev/null\nLogLevel VERBOSE\n')
        server_log = (self.work/'sshd.log').open('w')
        self.native_ssh_server_log = self.work/'sshd.log'
        self.addCleanup(server_log.close)
        server = subprocess.Popen([sshd, '-D', '-e', '-f', str(server_config)], stdout=server_log, stderr=server_log)
        def stop(process):
            if process.poll() is None: process.terminate()
            process.wait(timeout=5)
        self.addCleanup(stop, server)
        deadline = time.monotonic()+5
        while True:
            if server.poll() is not None:
                self.fail('unprivileged sshd failed: '+(self.work/'sshd.log').read_text())
            try:
                with socket.create_connection(('127.0.0.1', port), timeout=0.1): break
            except OSError:
                if time.monotonic()>deadline: self.fail('loopback sshd did not become ready')
                time.sleep(0.01)
        agent_socket = self.work/'agent.sock'
        agent = subprocess.Popen(['ssh-agent', '-D', '-a', str(agent_socket)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.addCleanup(stop, agent)
        deadline = time.monotonic()+5
        while not agent_socket.exists():
            self.assertIsNone(agent.poll())
            if time.monotonic()>deadline: self.fail('fixture agent did not become ready')
            time.sleep(0.01)
        self.env['SSH_AUTH_SOCK'] = str(agent_socket)
        subprocess.run(['ssh-add', str(identity)], env=self.env, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        known = self.work/'known_hosts'
        known.write_text('fixture-github '+hostkey.with_suffix('.pub').read_text())
        client_config = self.work/'ssh_config'
        client_config.write_text(f'Host github.com\n HostName 127.0.0.1\n Port {port}\n HostKeyAlias fixture-github\n'
                                 f' UserKnownHostsFile {known}\n GlobalKnownHostsFile /dev/null\n StrictHostKeyChecking yes\n'
                                 f' IdentityFile none\n IdentityAgent {agent_socket}\n BatchMode yes\n')
        native = 'ssh -F '+shlex.quote(str(client_config))+' -l '+shlex.quote(user)
        self.env['GIT_SSH_COMMAND'] = native+' -o ConnectTimeout=3'
        clone = self.work/'openssh-clone'
        self.git('clone', 'git@github.com:owner/repo.git', clone)
        self.assertIn('Accepted publickey', (self.work/'sshd.log').read_text())
        del self.env['GIT_SSH_COMMAND']
        self.git('config', 'core.sshCommand', native+' -o ConnectionAttempts=1', cwd=clone)
        linked = self.work/'linked'
        self.git('worktree', 'add', '-b', 'linked', linked, cwd=clone)
        self.change(linked, 'native worktree push')
        self.git('push', 'origin', 'HEAD:main', cwd=linked)
        self.change(self.seed, 'native worktree fetch')
        self.git('push', '--force', self.remote, 'main', cwd=self.seed)
        self.git('fetch', 'origin', cwd=linked)
        self.assertEqual(self.git('rev-parse', 'origin/main', cwd=linked).stdout,
                         self.git('rev-parse', 'HEAD', cwd=self.seed).stdout)
        self.assertEqual(self.broker_requests, [])
        wiring.reconcile(self.home, 'broker-first', 'apply')
        self.access = 'unavailable'
        trusted = known.read_text()
        known.write_text('fixture-github '+identity.with_suffix('.pub').read_text())
        denied = self.git('ls-remote', 'origin', cwd=linked, expected=None)
        self.assertNotEqual(denied.returncode, 0)
        self.assertIn('HOST IDENTIFICATION HAS CHANGED', denied.stderr)
        known.write_text(trusted)
        # Submodule URLs go through only the managed, strictly validating helper.
        self.env['GIT_SSH_COMMAND'] = native
        self.git('clone', '--bare', self.remote, self.remotes/'owner/sub.git')
        self.git('config', '-f', '.gitmodules', 'submodule.child.path', 'child', cwd=self.seed)
        self.git('config', '-f', '.gitmodules', 'submodule.child.url', 'git@github.com:owner/sub.git', cwd=self.seed)
        oid = self.git('rev-parse', 'HEAD', cwd=self.seed).stdout.strip()
        self.git('update-index', '--add', '--cacheinfo', '160000,'+oid+',child', cwd=self.seed)
        self.git('add', '.gitmodules', cwd=self.seed)
        self.git('commit', '-qm', 'Canonical routed submodule', cwd=self.seed)
        self.git('push', self.remote, 'main', cwd=self.seed)
        recursive = self.work/'recursive'
        self.git('clone', '--recurse-submodules', 'git@github.com:owner/repo.git', recursive)
        self.assertTrue((recursive/'child/file').is_file())
        self.assertTrue(any(row['repository']=='owner/sub' for row in self.broker_requests))
        self.assertEqual(self.git('config', '--get', 'protocol.subyard-github.allow').stdout, 'always\n')
        self.assertNotEqual(self.git('config', '--get', 'protocol.allow', expected=None).returncode, 0)
        self.assertNotEqual(self.git('-c', 'protocol.file.allow=never', 'submodule', 'add', str(self.remote), 'forbidden', cwd=recursive, expected=None).returncode, 0)

    def test_git_fetch_worker_observes_router_in_shared_worktree(self):
        log = self.start_https()
        self.access = 'available'
        clone, linked = self.work/'worker-clone', self.work/'worker-linked'
        self.git('clone', 'https://github.com/owner/repo.git', clone)
        self.git('worktree', 'add', '-b', 'linked', linked, cwd=clone)
        original = self.git('rev-parse', 'HEAD', cwd=linked).stdout
        self.change(self.seed, 'background route')
        self.git('push', self.remote, 'main', cwd=self.seed)
        spec = importlib.util.spec_from_file_location('native_fetch_worker', ROOT/'config/profiles/git-fetch/fetch.py')
        worker = importlib.util.module_from_spec(spec); spec.loader.exec_module(worker)
        wrapper = self.bin/'must-not-run'
        wrapper.write_text('#!/bin/sh\nexit 99\n'); wrapper.chmod(0o755)
        for mode in ('broker-first', 'broker-last'):
            wiring.reconcile(self.home, mode, 'apply')
            before = len(self.broker_requests)
            with patch.dict(os.environ, self.env, clear=True), patch.object(worker, 'GITHUB_CLIENT', wrapper):
                self.assertEqual(worker.fetch_repositories([clone, linked]), (1, 0))
            expected = [{'repository':'owner/repo', 'operation':'read'}] if mode == 'broker-first' else []
            self.assertEqual(self.broker_requests[before:], expected)
            self.assertEqual(self.git('rev-parse', 'origin/main', cwd=linked).stdout,
                             self.git('rev-parse', 'HEAD', cwd=self.seed).stdout)
            self.assertEqual(self.git('rev-parse', 'HEAD', cwd=linked).stdout, original)
            self.assertEqual(log.exists(), mode == 'broker-last')

    def test_broker_last_original_ssh_never_requests_broker_or_replays_push(self):
        wiring.reconcile(self.home, 'broker-last', 'apply')
        self.access = 'available'
        # Existing native coverage includes atomic/partial rejection, explicit leases,
        # hooks, SSH URLs, push options, pull and shallow clone.
        self.test_native_ssh_commands_options_hooks_and_no_replay()
        self.assertEqual(self.broker_requests, [])

    def test_broker_last_original_https_and_anonymous_access(self):
        wiring.reconcile(self.home, 'broker-last', 'apply')
        log = self.start_https()
        self.access = 'available'
        header = 'Authorization: Basic '+base64.b64encode(b'original-header:user-auth').decode()
        self.git('-c', 'http.https://github.com/.extraHeader='+header,
                 'ls-remote', 'https://github.com/owner/repo.git')
        self.assertTrue(self.auth and all(value=='original-header:user-auth' for value in self.auth))
        self.auth.clear()
        clone = self.work/'original-https'
        self.git('clone', 'https://github.com/owner/repo.git', clone)
        self.assertTrue(log.exists())
        progress = self.remote/'hooks/post-receive'
        progress.write_text('#!/bin/sh\ncat >/dev/null\nprintf "original-selected-progress\\n" >&2\n')
        progress.chmod(0o755)
        self.change(clone, 'original progress')
        result = self.git('push', 'origin', 'main', cwd=clone)
        self.assertIn('original-selected-progress', result.stderr)
        self.change(clone, 'original lost response')
        before = self.push_posts
        self.lose_push_response = True
        result = self.git('push', 'origin', 'main', cwd=clone, expected=None)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.push_posts-before, 1)
        self.assertEqual(self.git('--git-dir='+str(self.remote), 'rev-parse', 'main').stdout,
                         self.git('rev-parse', 'HEAD', cwd=clone).stdout)
        self.assertTrue(self.auth and all(value=='original:original-password' for value in self.auth))
        self.assertEqual(self.broker_requests, [])
        log.unlink()
        self.anonymous = True
        self.auth.clear()
        self.git('ls-remote', 'https://github.com/owner/repo.git')
        self.assertEqual(self.auth, [''])
        self.assertFalse(log.exists())
        self.assertEqual(self.broker_requests, [])

    def test_broker_last_failed_original_uses_broker_for_fetch_and_push(self):
        wiring.reconcile(self.home, 'broker-last', 'apply')
        log = self.start_https()
        self.access = 'available'
        self.original_failure = True
        self.env['GIT_SSH_COMMAND'] = 'false'
        for index, original in enumerate(('git@github.com:owner/repo.git', 'https://github.com/owner/repo.git')):
            clone = self.work/f'last-fallback-{index}'
            result = self.git('clone', original, clone)
            self.assertIn('original Git ref discovery failed; trying GitHub broker', result.stderr)
            self.assertNotIn('403', result.stderr)
            self.assertEqual((clone/'file').read_text(), 'one\n' if index == 0 else 'broker fallback push 0\n')
            self.assertEqual(self.broker_requests[-1], {'repository':'owner/repo', 'operation':'read'})
            self.change(clone, f'broker fallback push {index}')
            self.git('push', 'origin', 'main', cwd=clone)
            self.assertEqual(self.broker_requests[-1], {'repository':'owner/repo', 'operation':'push'})
            self.assertEqual(self.git('config', '--get', 'remote.origin.url', cwd=clone).stdout.strip(), original)
        self.assertNotIn('synthetic-broker-token', log.read_text())
        self.assertEqual(self.push_posts, 2)

    def test_broker_last_failed_broker_does_not_retry_original(self):
        wiring.reconcile(self.home, 'broker-last', 'apply')
        self.start_https()
        attempts = self.work/'original-attempts'
        ssh = self.bin/'fixture-ssh'
        ssh.write_text('#!/bin/sh\nprintf "attempt\\n" >> '+shlex.quote(str(attempts))+'\nprintf "tentative-private-diagnostic\\n" >&2\nexit 1\n')
        for state in ('unavailable', 'no-repo-access', 'insufficient-permissions', 'unknown', 'available'):
            self.access = state
            self.discovery_failure = True
            before = len(self.broker_requests)
            result = self.git('ls-remote', 'git@github.com:owner/repo.git', expected=None)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn('tentative-private-diagnostic', result.stderr)
            self.assertNotIn('403', result.stderr)
            self.assertNotIn('synthetic-broker-token', result.stderr)
            self.assertEqual(result.stdout, '')
            self.assertEqual(len(self.broker_requests)-before, 1)
        self.assertEqual(attempts.read_text().splitlines(), ['attempt']*5)
        wiring.reconcile(self.home, 'broker-first', 'apply')
        self.access = 'unavailable'
        self.original_failure = True
        result = self.git('ls-remote', 'https://github.com/owner/repo.git', expected=None)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('fatal: unable to access', result.stderr)

    def test_git_status_recognizes_both_modes_and_overrides(self):
        for mode in ('broker-first', 'broker-last'):
            wiring.reconcile(self.home, mode, 'apply')
            result = subprocess.run([str(self.engine), '_github-client', 'status', '--git'],
                                    env=self.env, text=True, capture_output=True, check=True)
            self.assertEqual(json.loads(result.stdout)['mode'], mode)
            self.assertEqual(json.loads(result.stdout)['state'], 'current')
            self.git('config', '--global', 'url.subyard-github::https://github.com/.insteadOf', 'https://other.invalid/')
            result = subprocess.run([str(self.engine), '_github-client', 'status', '--git'],
                                    env=self.env, text=True, capture_output=True, check=True)
            self.assertEqual(json.loads(result.stdout)['state'], 'overridden')
            self.git('config', '--global', '--unset-all', 'url.subyard-github::https://github.com/.insteadOf')

    def test_broker_https_isolation_and_original_https_credentials(self):
        log = self.start_https()
        self.access = 'available'
        (self.home/'.netrc').write_text('machine github.com login netrc-user password netrc-password\n')
        (self.home/'.netrc').chmod(0o600)
        self.git('config', '--global', 'credential.https://github.com.helper', str(self.bin/'original-credential'))
        trace = self.work/'trace2'
        for key, value in dict(eventTarget=trace, configParams='*', envVars='SUBYARD_GITHUB_GIT_TOKEN_V1').items():
            self.git('config', '--global', 'trace2.'+key, value)
        clone = self.work/'broker-clone'
        self.git('clone', 'https://github.com/owner/repo.git', clone)
        self.assertTrue(self.auth and all('synthetic-broker-token' in value for value in self.auth))
        self.assertFalse(log.exists(), 'broker token reached an ordinary helper')
        self.change(clone, 'broker push')
        self.git('push', '--atomic', 'origin', 'main', cwd=clone)
        self.assertFalse(log.exists())
        self.assertGreater(trace.stat().st_size, 0)
        for value in ('synthetic-broker-token', base64.b64encode(b'x-access-token:synthetic-broker-token').decode()):
            self.assertNotIn(value, trace.read_text(), 'the token entered a Git trace')
        (self.home/'.netrc').unlink()
        self.discovery_failure = True
        self.git('ls-remote', 'https://github.com/owner/repo.git')
        self.assertIn('original-password', self.auth[-1])
        self.assertNotIn('synthetic-broker-token', log.read_text())

        self.discovery_failure = False
        log.unlink()
        self.change(clone, 'lost response')
        self.lose_push_response = True
        result = self.git('push', 'origin', 'main', cwd=clone, expected=None)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.push_posts, 2)  # one normal push and one unreplayed lost reply
        self.assertFalse(log.exists())
        self.assertEqual(self.git('--git-dir='+str(self.remote), 'rev-parse', 'main').stdout, self.git('rev-parse', 'HEAD', cwd=clone).stdout)
        self.lose_push_response = False
        self.access = 'insufficient-permissions'
        self.auth.clear()
        inherited = dict(self.env, GIT_CONFIG_PARAMETERS="'credential.useHttpPath=true'", GIT_CONFIG_COUNT='1',
                         GIT_CONFIG_KEY_0='credential.username', GIT_CONFIG_VALUE_0='inherited-user')
        self.git('ls-remote', 'https://github.com/owner/repo.git', env=inherited)
        self.assertTrue(self.auth and all('original-password' in value for value in self.auth))
        self.assertIn('path=owner/repo.git', log.read_text())
        self.assertNotIn('synthetic-broker-token', log.read_text())

    def test_command_configuration_isolation_and_original_auth_preservation(self):
        log = self.start_https()
        self.access = 'available'
        store = self.work/'ordinary-store'
        store_helper = 'store --file='+shlex.quote(str(store))
        user_header = 'Authorization: Basic '+base64.b64encode(b'original-header:user-auth').decode()
        path = 'http.https://github.com/owner/repo.git.'
        self.git('config', '--global', path+'extraHeader', user_header)
        self.git('config', '--global', path+'proactiveAuth', 'none')
        (self.home/'.netrc').write_text('machine github.com login x-access-token password ordinary-netrc-password\n')
        (self.home/'.netrc').chmod(0o600)
        inherited = dict(self.env, GIT_CONFIG_COUNT='2', GIT_CONFIG_KEY_0='credential.helper',
                         GIT_CONFIG_VALUE_0=str(self.bin/'original-credential'),
                         GIT_CONFIG_KEY_1=path+'extraHeader', GIT_CONFIG_VALUE_1=user_header,
                         GIT_CONFIG_PARAMETERS="'credential.helper="+store_helper+"' 'http.emptyAuth=true'")
        args = ('-c', 'credential.helper='+store_helper, '-c', path+'extraHeader='+user_header,
                '-c', path+'proactiveAuth=none', 'ls-remote', 'https://github.com/owner/repo.git')
        self.git(*args, env=inherited)
        self.assertTrue(self.auth and all(value=='x-access-token:synthetic-broker-token' for value in self.auth))
        self.assertFalse(store.exists(), 'broker token entered ordinary store')
        self.assertFalse(log.exists(), 'ordinary helper ran for broker authorization')
        self.access = 'insufficient-permissions'
        self.auth.clear()
        result = self.git(*args, env=inherited)
        self.assertIn('permissions are insufficient', result.stderr)
        self.assertTrue(self.auth and all(value=='original-header:user-auth' for value in self.auth))
        if store.exists(): self.assertNotIn('synthetic-broker-token', store.read_text())
        if log.exists(): self.assertNotIn('synthetic-broker-token', log.read_text())

    def test_explicit_run_isolates_legacy_token_with_custom_socket_and_no_fallback(self):
        wiring.reconcile(self.home, 'broker-last', 'apply')
        log = self.start_https()
        custom = self.work/'custom.sock'
        (self.home/'.local/share/subyard/github.sock').rename(custom)
        store = self.work/'legacy-store'
        helper = 'store --file='+shlex.quote(str(store))
        inherited = dict(self.env, GIT_CONFIG_PARAMETERS="'credential.helper="+helper+"'",
                         GIT_CONFIG_COUNT='1', GIT_CONFIG_KEY_0='credential.helper', GIT_CONFIG_VALUE_0=helper)
        command = [str(self.engine), '_github-client', '--socket', str(custom), 'run', '--',
                   'git', '-c', 'credential.helper='+helper, 'ls-remote', 'https://github.com/owner/repo.git']
        result = subprocess.run(command, env=inherited, capture_output=True, text=True, timeout=20)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(self.auth and all(value=='x-access-token:synthetic-broker-token' for value in self.auth))
        self.assertEqual(self.broker_requests, [{'repository':'owner/repo'}])
        self.assertFalse(store.exists())
        self.assertFalse(log.exists())
        self.legacy_available = False
        before = len(self.auth)
        result = subprocess.run(command, env=inherited, capture_output=True, text=True, timeout=20)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('explicit GitHub broker authorization failed', result.stderr)
        self.assertNotIn('using original authentication', result.stderr)
        self.assertEqual(len(self.auth), before)
        self.assertFalse(store.exists())
        self.assertFalse(log.exists())
        command[-1] = 'git@github.com:owner/repo.git'
        before = len(self.broker_requests)
        result = subprocess.run(command, env=inherited, capture_output=True, text=True, timeout=20)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.broker_requests), before)

    def start_gh_api(self, pulls):
        class API(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_): pass
            def do_POST(self):
                request = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                repository = dict(id='R', name='repo', owner=dict(login='owner'), defaultBranchRef=dict(name='main'),
                                  url='https://github.com/owner/repo', sshUrl='git@github.com:owner/repo.git',
                                  pullRequest=pulls.get(request['variables'].get('pr_number')))
                payload = json.dumps(dict(data=dict(repository=repository))).encode()
                self.send_response(200); self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(payload))); self.end_headers(); self.wfile.write(payload)
        class UnixServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
            daemon_threads = True
        path = self.work/'api.sock'
        server = UnixServer(str(path), API)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close); self.addCleanup(server.shutdown)
        return path

    @unittest.skipUnless(shutil.which('gh'), 'gh is not installed')
    def test_run_gh_recognizes_routed_remotes(self):
        self.start_https()
        self.access = 'available'
        self.git('branch', 'topic', cwd=self.seed)
        self.git('push', self.remote, 'topic', 'topic:refs/pull/1/head', 'topic:refs/pull/2/head', cwd=self.seed)
        pulls = {number: dict(id=f'P{number}', number=number, title='Fixture pull', state='OPEN', headRefName=branch,
                              headRepository=dict(id='H', name='repo'), headRepositoryOwner=dict(id='O', login=owner),
                              isCrossRepository=owner != 'owner', maintainerCanModify=True)
                 for number, owner, branch in ((1, 'owner', 'topic'), (2, 'contributor', 'fork-topic'))}
        settings = self.home/'.config/gh/config.yml'
        settings.parent.mkdir(parents=True)
        # A login of the user must not replace the broker's identity.
        (self.home/'.netrc').write_text('machine github.com login netrc-user password netrc-password\n')
        (self.home/'.netrc').chmod(0o600)
        self.git('config', '--global', 'http.https://github.com/.extraHeader', 'Authorization: Basic '+base64.b64encode(b'header:user').decode())
        api = self.start_gh_api(pulls)
        run = [str(self.engine), '_github-client', 'run']
        def wrapped(*command, cwd):
            result = subprocess.run([*run, *command], cwd=cwd, env=self.env, text=True, capture_output=True, timeout=30)
            self.assertEqual(result.returncode, 0, result.stderr)
            return result.stdout
        broken = self.work/'broken'
        self.git('init', '-q', broken)
        (broken/'.git/config').write_text('[broken\n')
        for mode in ('off', 'broker-first', 'broker-last'):
            wiring.reconcile(self.home, mode, 'apply')
            for protocol, prefix in (('https', 'https://github.com/'), ('ssh', 'git@github.com:'), ('ssh', 'ssh://git@github.com/')):
                with self.subTest(mode=mode, origin=prefix):
                    settings.write_text(f'version: "1"\nhttp_unix_socket: {api}\ngit_protocol: {protocol}\n')
                    clone = self.work/f'gh-{mode}-{prefix[:5].strip(":/")}'
                    self.git('clone', '-q', self.remote, clone)
                    self.git('remote', 'set-url', 'origin', prefix+'owner/repo.git', cwd=clone)
                    self.auth.clear()
                    ssh = self.sshlog.read_text() if self.sshlog.exists() else ''
                    self.assertIn('Fixture pull', wrapped('--', 'gh', 'pr', 'view', '1', '--json', 'title', cwd=clone))
                    wrapped('--', 'gh', 'pr', 'checkout', '1', cwd=clone)
                    self.assertEqual(self.git('rev-parse', '--abbrev-ref', '@{upstream}', cwd=clone).stdout, 'origin/topic\n')
                    # The same in a script, with a separate push address, and in a nested run
                    # that starts in a repository with a broken configuration.
                    self.git('config', 'remote.origin.pushurl', 'git@github.com:owner/repo.git', cwd=clone)
                    wrapped('--repo', 'owner/repo', '--', *run, '--repo', 'owner/repo', '--', 'sh', '-c', 'cd "$1" && gh pr checkout 2', 'sh', str(clone), cwd=broken)
                    self.assertEqual(self.git('branch', '--show-current', cwd=clone).stdout, 'fork-topic\n')
                    copy = clone.with_suffix('.copy')
                    wrapped('--', 'gh', 'repo', 'clone', 'owner/repo', str(copy), cwd=clone)
                    self.assertNotIn('subyard-github', (copy/'.git/config').read_text())
                    fork = 'https://github.com/' if protocol == 'https' else 'git@github.com:'
                    self.assertEqual(self.git('config', 'branch.fork-topic.remote', cwd=clone).stdout, fork+'contributor/repo.git\n')
                    self.assertNotIn('subyard-github', (clone/'.git/config').read_text())
                    if protocol == 'ssh':
                        self.assertEqual(self.sshlog.read_text()[len(ssh):], 'git-upload-pack\n'*3)
                        self.assertEqual(self.auth, [])
                    elif mode != 'off':
                        self.assertEqual(set(self.auth), {'x-access-token:synthetic-broker-token'})
                    before = len(self.broker_requests)
                    self.git('fetch', 'origin', cwd=clone, expected=None if mode == 'off' else 0)
                    self.assertEqual(self.broker_requests[before:],
                                     [dict(repository='owner/repo', operation='read')] if mode == 'broker-first' else [])
                    self.assertEqual(self.git('remote', 'get-url', 'origin', cwd=clone).stdout,
                                     ('' if mode == 'off' else 'subyard-github::')+prefix+'owner/repo.git\n')

    def test_run_without_a_token_does_not_ask_for_another_login(self):
        self.start_https()
        self.git('config', '--global', '--unset-all', 'credential.helper')
        askpass = self.bin/'askpass'
        askpass.write_text(f'#!/bin/sh\necho asked >> {self.work}/asked\necho other\n')
        askpass.chmod(0o755)
        command = [str(self.engine), '_github-client', 'run', '--', 'sh', '-c', 'git ls-remote https://github.com/owner/repo.git']
        def attempt():
            # Without --repo the wrapper itself takes the first token, for the default installation.
            return subprocess.run(command, cwd=self.work, env=dict(self.env, GIT_ASKPASS=str(askpass)),
                                  text=True, capture_output=True, timeout=30)
        self.refused_repository = 'owner/repo'
        for mode in ('off', 'broker-first'):
            with self.subTest(mode=mode):
                wiring.reconcile(self.home, mode, 'apply')
                result = attempt()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('GitHub App is not installed on the repository', result.stderr)
                self.assertFalse((self.work/'asked').exists())
                self.assertFalse(any(self.auth))
        wiring.reconcile(self.home, 'off', 'apply')
        self.anonymous = True
        self.assertIn('refs/heads/main', attempt().stdout)

    def test_fallback_reasons_and_selected_native_errors(self):
        log = self.start_https()
        reasons = {'no-repo-access':'has no repository access', 'insufficient-permissions':'permissions are insufficient',
                   'unknown':'permissions are unknown', 'unavailable':'broker is unavailable'}
        for state, reason in reasons.items():
            self.access = state
            result = self.git('ls-remote', 'https://github.com/owner/repo.git')
            self.assertIn(reason+'; using original authentication', result.stderr)
            failed = self.git('ls-remote', 'git@github.com:owner/repo.git',
                              env=dict(self.env, GIT_SSH_COMMAND='false'), expected=None)
            self.assertNotEqual(failed.returncode, 0)
            self.assertIn(reason+'; using original authentication', failed.stderr)
        self.access = 'available'
        self.discovery_failure = True
        result = self.git('ls-remote', 'https://github.com/owner/repo.git')
        self.assertIn('broker ref discovery failed; using original authentication', result.stderr)
        self.assertNotIn('403', result.stderr)
        self.discovery_failure = False
        if log.exists(): log.unlink()
        clone = self.work/'native-errors'
        self.git('clone', 'https://github.com/owner/repo.git', clone)
        progress = self.remote/'hooks/post-receive'
        progress.write_text('#!/bin/sh\ncat >/dev/null\nprintf "fixture-selected-native-progress\\n" >&2\n')
        progress.chmod(0o755)
        self.change(clone, 'native progress')
        result = self.git('push', 'origin', 'main', cwd=clone)
        self.assertIn('fixture-selected-native-progress', result.stderr)
        hook = self.remote/'hooks/pre-receive'
        hook.write_text('#!/bin/sh\ncat >/dev/null\nprintf "fixture-selected-native-error synthetic-broker-token\\n" >&2\nexit 1\n')
        hook.chmod(0o755)
        self.change(clone, 'reject with native diagnostic')
        before = self.push_posts
        result = self.git('push', 'origin', 'main', cwd=clone, expected=None)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('fixture-selected-native-error', result.stderr)
        self.assertIn('[redacted]', result.stderr)
        self.assertNotIn('synthetic-broker-token', result.stderr)
        self.assertEqual(self.push_posts-before, 1)
        self.assertFalse(log.exists())


class GitVersionsTest(GitFixture):
    def test_git_versions(self):
        self.start_https()
        self.remote.rename(self.remote.with_suffix('.seed'))
        https = 'https://github.com/owner/repo.git'
        for fmt in ('sha1', 'sha256'):
            paths = [('curl', https), ('native', 'git@github.com:owner/repo.git')]
            if fmt == 'sha256':
                paths.append(('broker', https))
            for path, url in paths:
                with self.subTest(format=fmt, path=path):
                    if path == 'broker':
                        self.assertEqual(self.broker_requests, [])
                        self.assertFalse(any(self.auth))
                        self.auth.clear()
                        self.credential_free = self.anonymous = False
                        self.access = 'available'
                        wiring.reconcile(self.home, 'broker-first', 'apply')
                        # Keep the socket in TMPDIR even when its absolute path is too long.
                        home_fd = os.open(self.home, os.O_DIRECTORY)
                        self.addCleanup(os.close, home_fd)
                        self.env['HOME'] = f'/proc/{os.getpid()}/fd/{home_fd}'
                        self.start_broker(Path(self.env['HOME']))
                    self.git('init', '--bare', '--initial-branch=main', '--object-format='+fmt, self.remote)
                    clone = self.work/f'{path}-{fmt}'
                    self.git('clone', url, clone)
                    self.assertEqual(self.git('rev-parse', '--show-object-format', cwd=clone).stdout.strip(), fmt)
                    (clone/'file').write_text('one\n')
                    self.git('add', 'file', cwd=clone)
                    self.git('commit', '-qm', 'Initial fixture', cwd=clone)
                    self.git('push', 'origin', 'HEAD:refs/heads/main', cwd=clone)
                    shallow = clone.with_suffix('.shallow')
                    self.git('clone', '--depth=1', '--no-single-branch', url, shallow)
                    self.assertEqual(self.git('rev-parse', '--is-shallow-repository', cwd=shallow).stdout, 'true\n')
                    self.change(clone, 'two')
                    self.git('push', 'origin', 'HEAD:main', 'HEAD:refs/heads/branch', cwd=clone)
                    self.git('fetch', 'origin', cwd=shallow)
                    self.assertEqual(self.git('show', 'origin/branch:file', cwd=shallow).stdout, 'two\n')
                    self.git('push', 'origin', ':branch', cwd=clone)
                    self.assertEqual(self.git('ls-remote', url, 'refs/heads/branch').stdout, '')
                    if fmt == 'sha256':
                        result = self.git('fetch', url, cwd=self.seed, expected=None)
                        self.assertNotEqual(result.returncode, 0)
                        self.assertRegex(result.stderr, r'(?m)^(fatal|error): .+')
                    for key in ('allowFilter', 'allowReachableSHA1InWant'):
                        self.git('--git-dir='+str(self.remote), 'config', 'uploadpack.'+key, 'true')
                    for filter_spec in ('blob:none', 'tree:0'):
                        partial = clone.with_suffix('.'+filter_spec.replace(':', '-'))
                        result = self.git('clone', '--no-checkout', '--filter='+filter_spec, url, partial)
                        self.assertNotIn('subyard-github:', result.stderr)
                        self.assertIn('?', self.git('rev-list', '--objects', '--missing=print', 'HEAD', cwd=partial).stdout)
                        self.assertEqual(self.git('show', 'HEAD:file', cwd=partial).stdout, 'two\n')
                        self.assertIn('?', self.git('rev-list', '--objects', '--missing=print', 'HEAD', cwd=partial).stdout)
                        result = self.git('fetch', '--refetch', '--no-filter', 'origin', cwd=partial)
                        self.assertNotIn('subyard-github:', result.stderr)
                        self.assertNotIn('?', self.git('rev-list', '--objects', '--missing=print', 'HEAD', cwd=partial).stdout)
                self.remote.rename(self.remote.with_suffix(f'.{path}-{fmt}'))
        self.assertTrue(self.broker_requests)
        self.assertTrue(self.auth)
        self.assertTrue(all(value == 'x-access-token:synthetic-broker-token' for value in self.auth))


if __name__ == '__main__':
    unittest.main()
