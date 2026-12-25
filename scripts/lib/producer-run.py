#!/usr/bin/env python3
"""Own the disk scratch and PID namespace of the two temporary producers."""
import contextlib
import ctypes
import fcntl
import json
import hashlib
import re
import tempfile
import os
from pathlib import Path
import signal
import stat
import subprocess
import sys
import tarfile
import threading

LIBC = ctypes.CDLL(None, use_errno=True)
LIBC.mount.argtypes = (ctypes.c_char_p, ctypes.c_char_p, ctypes.c_char_p, ctypes.c_ulong, ctypes.c_void_p)
VERSION = "subyard-producer-v4"
LEGACY_VERSION = "subyard-producer-v3"


# The mark of guest-work.sh: work that may have left packages unfinished.
MARK = Path("/var/lib/subyard/guest-work-running")


def report_failure(error):
    message = "operation failed; inspect preserved storage before retrying"
    for _ in range(4):
        if type(error) is ValueError and error.args in (
                ("producer busy",), ("producer busy while namespace exits",),
                ("foreign operation storage",), ("invalid shared temporary directory",)):
            message = error.args[0]
            break
        error = error.__cause__
        if error is None:
            break
    print("producer: " + message, file=sys.stderr)


def pdeath(parent):
    if LIBC.prctl(1, signal.SIGKILL, 0, 0, 0) or os.getppid() != parent:
        os._exit(130)


def code(status):
    return status if status >= 0 else 128 - status


def directory(path, create=False):
    fd = os.open("/", os.O_RDONLY | os.O_DIRECTORY)
    try:
        for part in Path(path).parts[1:]:
            if create:
                try:
                    os.mkdir(part, 0o700, dir_fd=fd)
                except FileExistsError:
                    pass
            child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            os.close(fd)
            fd = child
        return fd
    except BaseException:
        os.close(fd)
        raise


def repair_private(fd):
    """Narrow our own broader single-link file or directory in place.

    This source also runs inside the guest through python3 -c, where the shared
    safefs module is absent; it mirrors safefs.repair_mode: a regular file loses
    set-ID and sticky bits, a directory keeps them.
    """
    info = os.fstat(fd)
    keep = 0o7700 if stat.S_ISDIR(info.st_mode) else 0o700
    if (info.st_uid == os.getuid() and info.st_mode & 0o077
            and (stat.S_ISDIR(info.st_mode) or stat.S_ISREG(info.st_mode) and info.st_nlink == 1)):
        os.fchmod(fd, stat.S_IMODE(info.st_mode) & keep)


def read_state(fd):
    repair_private(fd)
    info = os.fstat(fd)
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_nlink != 1 or info.st_mode & 0o077:
        raise ValueError("unsafe operation receipt")
    os.lseek(fd, 0, os.SEEK_SET)
    state = json.loads(os.read(fd, 2048))
    if not isinstance(state, dict):
        raise ValueError("invalid operation receipt")
    return state


def write_state(fd, state):
    # Keep one fixed-size record: interruption cannot leave a shorter JSON value
    # followed by the previous record's suffix. The stable inode owns the flock.
    data = json.dumps(state).encode()
    if len(data) > 2048 or os.pwrite(fd, data.ljust(2048, b" "), 0) != 2048:
        raise ValueError("operation receipt write failed")
    os.fsync(fd)


def inode(fd):
    info = os.fstat(fd)
    return [info.st_dev, info.st_ino]


def durable_inode(fd):
    try:
        filesystem = os.fstatvfs(fd).f_fsid
    except AttributeError as error:
        raise ValueError("filesystem identity unavailable") from error
    if type(filesystem) is not int or filesystem <= 0:
        raise ValueError("filesystem identity unavailable")
    return [filesystem, os.fstat(fd).st_ino]


def validate_state(state, kind, version):
    if state.get("version") != version or state.get("kind") != kind:
        raise ValueError("foreign operation storage")
    for name in ("root", "owner", "data"):
        identity = state.get(name)
        if not isinstance(identity, list) or len(identity) != 2 or any(type(value) is not int or value < 0 for value in identity):
            raise ValueError("invalid operation receipt")
    if "active" not in state:
        raise ValueError("invalid operation receipt")
    identity = state["active"]
    if identity is not None and (not isinstance(identity, list) or len(identity) != 3
            or type(identity[0]) is not int or not 1 < identity[0] < 2**31
            or not isinstance(identity[1], str) or not re.fullmatch(r"[0-9]{1,20}", identity[1])
            or not isinstance(identity[2], str) or not re.fullmatch(r"[a-f0-9-]{36}", identity[2])):
        raise ValueError("invalid operation receipt")


def verify_paths(parent, name, control, lock, data):
    for directory_fd, entry, fd in ((parent, name, control), (control, ".owner", lock), (control, "data", data)):
        current = os.stat(entry, dir_fd=directory_fd, follow_symlinks=False)
        if inode(fd) != [current.st_dev, current.st_ino]:
            raise ValueError("operation path replaced; preserved")


class Storage:
    def __init__(self, path, kind, legacy=False):
        self.path, self.kind = path, kind
        self.version = LEGACY_VERSION if legacy else VERSION
        self.identity = inode if legacy else durable_inode
        self.parent = directory(str(path.parent), create=True)
        try:
            os.mkdir(path.name, 0o700, dir_fd=self.parent)
            os.chmod(path.name, 0o700, dir_fd=self.parent, follow_symlinks=False)
            created = True
        except FileExistsError:
            created = False
        self.control = os.open(path.name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=self.parent)
        repair_private(self.control)
        info = os.fstat(self.control)
        if info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise ValueError("unsafe operation directory")
        fs = subprocess.check_output(["findmnt", "-n", "-o", "FSTYPE", "-T", str(path)], text=True).strip()
        if fs not in ("ext2", "ext3", "ext4", "xfs", "btrfs", "zfs", "f2fs", "bcachefs"):
            raise ValueError("operation scratch requires verified disk storage")
        if created:
            self.lock = os.open(".owner", os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=self.control)
            os.fchmod(self.lock, 0o600)
            os.mkdir("data", 0o700, dir_fd=self.control)
            os.chmod("data", 0o700, dir_fd=self.control, follow_symlinks=False)
            self.data = os.open("data", os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=self.control)
            write_state(self.lock, dict(version=self.version, kind=kind, root=self.identity(self.control),
                        owner=self.identity(self.lock), data=self.identity(self.data), active=None))
        else:
            self.lock = os.open(".owner", os.O_RDWR | os.O_NONBLOCK | os.O_NOFOLLOW, dir_fd=self.control)
            self.data = os.open("data", os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=self.control)
        repair_private(self.data)
        info = os.fstat(self.data)
        if info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise ValueError("unsafe operation directory")
        try:
            fcntl.flock(self.lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise ValueError("producer busy")
        state = self.read()
        self.authenticated = self.matches(state)
        if not legacy and not self.authenticated:
            raise ValueError("foreign operation storage")
        if active(state.get("active")):
            raise ValueError("producer busy while namespace exits")
        self.verify()

    def read(self):
        state = read_state(self.lock)
        validate_state(state, self.kind, self.version)
        return state

    def matches(self, state):
        return all(state[name] == self.identity(fd) for name, fd in
                   (("root", self.control), ("owner", self.lock), ("data", self.data)))

    def verify(self):
        verify_paths(self.parent, self.path.name, self.control, self.lock, self.data)

    def bridge(self):
        return [self.parent, self.path.name, self.control, self.lock, self.data, self.authenticated]


def write_bridge_active(bridge, kind, identity):
    parent, name, control, lock, data, authenticated = bridge
    verify_paths(parent, name, control, lock, data)
    state = read_state(lock)
    validate_state(state, kind, LEGACY_VERSION)
    matches = all(state[key] == inode(fd) for key, fd in (("root", control), ("owner", lock), ("data", data)))
    if matches != authenticated:
        raise ValueError("foreign operation storage")
    if authenticated:
        state["active"] = identity
        write_state(lock, state)


def clear(fd):
    """Never resolve an owned tree through a replaceable pathname."""
    for name in os.listdir(fd):
        info = os.stat(name, dir_fd=fd, follow_symlinks=False)
        if stat.S_ISDIR(info.st_mode):
            child = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            try:
                if inode(child) != [info.st_dev, info.st_ino]:
                    raise ValueError("operation directory replaced")
                clear(child)
                current = os.stat(name, dir_fd=fd, follow_symlinks=False)
                if inode(child) != [current.st_dev, current.st_ino]:
                    raise ValueError("operation directory replaced")
                os.rmdir(name, dir_fd=fd)
            finally:
                os.close(child)
        else:
            os.unlink(name, dir_fd=fd)


def active(identity):
    if not identity or identity[2] != Path("/proc/sys/kernel/random/boot_id").read_text().strip():
        return False
    try:
        fields = Path(f"/proc/{identity[0]}/stat").read_text().rsplit(") ", 1)[1].split()
        return fields[19] == identity[1] and fields[0] not in ("Z", "X")
    except (FileNotFoundError, ProcessLookupError):
        # Reading an exiting process's stat fails with ESRCH after the open.
        return False


def inside():
    data = int(os.environ["SUBYARD_PRODUCER_DATA_FD"])
    original_ns = int(os.environ["SUBYARD_PRODUCER_NS_FD"])
    before = os.readlink(f"/proc/self/fd/{original_ns}")
    if not before.startswith("pid:[") or before == os.readlink("/proc/self/ns/pid"):
        raise ValueError("private PID namespace missing")
    expected = os.stat("tmp", dir_fd=data, follow_symlinks=False)
    actual = os.stat("/tmp")
    if [expected.st_dev, expected.st_ino] != [actual.st_dev, actual.st_ino]:
        raise ValueError("private disk temporary mount missing")


def bind(fd, target):
    before = os.open(".", os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fchdir(fd)
        if LIBC.mount(b".", os.fsencode(target), None, 4096, None):
            raise OSError(ctypes.get_errno(), "private temporary bind failed: " + target)
    finally:
        os.fchdir(before)
        os.close(before)


def extract(mode):
    target = Path("/tmp/profile")
    target.mkdir(mode=0o700)
    with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as archive:
        for member in archive:
            path = Path(member.name)
            if path.is_absolute() or ".." in path.parts or not (member.isfile() or member.isdir()):
                raise ValueError("unsafe profile archive")
            destination = target / path
            if member.isdir():
                destination.mkdir(parents=True, exist_ok=True)
            else:
                destination.parent.mkdir(parents=True, exist_ok=True)
                with destination.open("xb") as out, archive.extractfile(member) as source:
                    while block := source.read(65536):
                        out.write(block)
                destination.chmod(member.mode & 0o777)
    return ["/bin/bash", str(target / "provision.sh"), *(["--check"] if mode == "check" else [])]


def worker(kind, lock, data, original_ns, bindings, bridge, command):
    if os.getpid() != 1:
        raise ValueError("private PID namespace missing")
    # Inherited directory FDs pin the parent's mount namespace. Reopen and check
    # their identities in this mount namespace before using them as bind sources.
    def local(fd):
        current = directory(os.readlink(f"/proc/self/fd/{fd}"))
        if inode(current) != inode(fd):
            raise ValueError("operation bind source replaced")
        return current
    data = local(data)
    bindings = [(path, local(fd)) for path, fd in bindings]
    # /proc stays visible: hooks must still detect pre-existing guest workloads.
    fields = Path("/proc/self/stat").read_text().rsplit(") ", 1)[1].split()
    outer_pid = int(Path("/proc/self/stat").read_text().split(" ", 1)[0])
    state = read_state(lock)
    state["active"] = [outer_pid, fields[19], Path("/proc/sys/kernel/random/boot_id").read_text().strip()]
    write_bridge_active(bridge, kind, state["active"])
    write_state(lock, state)
    for name, target in (("tmp", "/tmp"), ("var-tmp", "/var/tmp"), ("shm", "/dev/shm")):
        os.mkdir(name, 0o777, dir_fd=data)
        os.chmod(name, 0o1777, dir_fd=data)
        child = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=data)
        try:
            bind(child, target)
        finally:
            os.close(child)
    for target, fd in sorted(bindings, key=lambda item: len(item[0])):
        Path(target).mkdir(parents=True, exist_ok=True)
        bind(fd, target)
    os.environ.update(TMPDIR="/tmp", SUBYARD_PRODUCER_DATA_FD=str(data), SUBYARD_PRODUCER_NS_FD=str(original_ns))
    if kind == "profile":
        # Root's direct manager socket rejects an ancestor's PID-zero peercred.
        # Use systemctl's documented route through the guest's existing bus.
        os.environ["SYSTEMCTL_FORCE_BUS"] = "1"
        command = extract(command[0])
    applies = kind == "profile" and command[-1] != "--check"
    if applies:
        with contextlib.suppress(OSError):  # Without the mark the hook still runs, as in guest-work.sh.
            MARK.write_text("profile hook\n")
    child = subprocess.Popen(command, stdin=subprocess.DEVNULL, pass_fds=(data, original_ns),
                             stdout=subprocess.DEVNULL if kind == "profile" and command[-1] == "--check" else None)
    if kind == "profile":
        def disconnected():
            # Controller retains stdin after tar EOF; only loss of its lifetime
            # pipe reaches this read. PID1 death kills even detached children.
            while os.read(0, 65536):
                pass
            os._exit(130)
        threading.Thread(target=disconnected, daemon=True).start()
    status = code(child.wait())
    if applies and status <= 128:
        with contextlib.suppress(OSError):
            MARK.unlink()
    try:
        os.kill(-1, signal.SIGKILL)
    except ProcessLookupError:
        pass
    while True:
        try:
            os.waitpid(-1, 0)
        except ChildProcessError:
            break
    return status


def launch(source, kind, root, command):
    if kind != "profile" or root:
        raise ValueError("unknown producer kind")
    legacy_path = Path("/var/lib/subyard/profile-operation")
    storage_path = legacy_path.with_name("profile-operation-v4")
    parent = os.getppid()
    pdeath(parent)
    # The genuine v3 slot remains an interoperable lock and active-process fence.
    # Its old data is opaque: a v4 operation never cleans or adopts it.
    try:
        legacy = Storage(legacy_path, kind, legacy=True)
        storage = Storage(storage_path, kind)
    except (OSError, ValueError) as error:
        raise ValueError("preserved operation storage; inspect the state before retrying") from error
    lock, data = storage.lock, storage.data
    clear(data)
    original_ns = os.open("/proc/self/ns/pid", os.O_RDONLY)
    bindings = []
    # Explicit migration directories stay visible; all other scratch is private.
    for path in json.loads(command.pop(0)):
        if str(Path(path)) != path or not any(path.startswith(prefix + "/") for prefix in ("/tmp", "/var/tmp", "/dev/shm")) or ".." in Path(path).parts:
            raise ValueError("invalid shared temporary directory")
        try:
            fd = directory(path)
        except FileNotFoundError:
            continue
        bindings.append((path, fd))
    bridge = legacy.bridge()
    inherited = (lock, data, original_ns, legacy.parent, legacy.control, legacy.lock, legacy.data, *(fd for _, fd in bindings))
    args = ["unshare", *(["--user", "--map-root-user"] if os.getuid() else []),
            "--mount", "--pid", "--fork", "--kill-child=SIGKILL",
            "/usr/bin/python3", "-B", "-c", source, "worker", kind, str(lock), str(data), str(original_ns),
            json.dumps(bindings), json.dumps(bridge), *command]
    owner = os.getpid()
    process = subprocess.Popen(args, pass_fds=inherited, preexec_fn=lambda: pdeath(owner))
    cancelled = 0
    def interrupted(signum, _frame):
        nonlocal cancelled
        cancelled = signum
        if process.poll() is None:
            process.kill()
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGINT, interrupted)
    signal.signal(signal.SIGHUP, interrupted)
    status = code(process.wait())
    if cancelled:
        status = 128 + cancelled
    return finish(storage, legacy, status)


def finish(storage, legacy, status):
    try:
        storage.verify()
        legacy.verify()
        state = storage.read()
        if not storage.matches(state):
            raise ValueError("foreign operation storage")
        # Killing unshare can complete its wait before namespace PID1 exits.
        # Preserve both durable fences and data until the actual owner is gone.
        if active(state.get("active")) or active(legacy.read().get("active")):
            raise ValueError("producer busy while namespace exits")
        clear(storage.data)
        storage.verify()
        state["active"] = None
        write_state(storage.lock, state)
        write_bridge_active(legacy.bridge(), storage.kind, None)
    except (OSError, ValueError) as error:
        report_failure(error)
        return status or 125
    return status


def source_identity(info, digest=None):
    result = dict(mode=info.st_mode, device=info.st_dev, inode=info.st_ino,
                  size=info.st_size, modified=info.st_mtime_ns, changed=info.st_ctime_ns,
                  links=info.st_nlink, uid=info.st_uid, gid=info.st_gid)
    if digest is not None:
        result["digest"] = digest
    return result


def capture_additional_source(target, name, source):
    """Use the resolved source's native authority, never an environment path."""
    if not re.fullmatch(r"[a-zA-Z0-9_.-]+", name) or name in (".", ".."):
        raise ValueError("invalid additional provision source")
    path = Path(source["path"])
    root = str(path.parent)
    anchor = re.match(r"^/proc/[1-9][0-9]*/fd/(?:0|[1-9][0-9]*)(?=/|$)", root)
    fd = os.open(anchor[0] if anchor else "/", os.O_RDONLY | os.O_DIRECTORY)
    parts = Path(root[len(anchor[0]):]).parts if anchor else path.parent.parts[1:]
    try:
        for part in parts:
            if part in ("/", ""):
                continue
            child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            os.close(fd)
            fd = child
        def check_parents():
            for parent, expected in source["parents"].items():
                info = os.stat(parent) if re.fullmatch(r"/proc/[1-9][0-9]*/fd/(?:0|[1-9][0-9]*)", parent) else os.lstat(parent)
                actual = dict(mode=info.st_mode, device=info.st_dev, inode=info.st_ino,
                              size=0, modified=0, changed=0, links=0, uid=info.st_uid, gid=info.st_gid)
                if actual != expected:
                    raise ValueError("additional provision source parent changed")
        check_parents()
        child = os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd)
        with os.fdopen(child, "rb") as payload:
            info = os.fstat(payload.fileno())
            if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
                raise ValueError("unsafe additional provision source")
            digest = hashlib.file_digest(payload, "sha256").hexdigest()
            if source_identity(info, digest) != source["identity"]:
                raise ValueError("additional provision source changed")
            payload.seek(0)
            member = tarfile.TarInfo(name)
            member.size, member.mode = info.st_size, stat.S_IMODE(info.st_mode)
            target.addfile(member, payload)
            if source_identity(os.fstat(payload.fileno()), digest) != source["identity"]:
                raise ValueError("additional provision source changed during capture")
        check_parents()
    finally:
        os.close(fd)


def capture_bundle(binding):
    """Capture the approved regular-file tree before starting the guest command."""
    root = binding["root"]
    anchor = re.match(r"^/proc/[1-9][0-9]*/fd/(?:0|[1-9][0-9]*)(?=/|$)", root)
    if anchor:
        fd = os.open(anchor[0], os.O_RDONLY | os.O_DIRECTORY)
        parts = Path(root[len(anchor[0]):]).parts
    else:
        fd = os.open("/", os.O_RDONLY | os.O_DIRECTORY)
        parts = Path(root).parts[1:]
    try:
        for part in parts:
            if part in ("/", ""):
                continue
            child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            os.close(fd)
            fd = child
        def check_parents():
            for parent, expected in binding["parents"].items():
                info = os.stat(parent) if re.fullmatch(r"/proc/[1-9][0-9]*/fd/(?:0|[1-9][0-9]*)", parent) else os.lstat(parent)
                actual = dict(mode=info.st_mode, device=info.st_dev, inode=info.st_ino,
                              size=0, modified=0, changed=0, links=0, uid=info.st_uid, gid=info.st_gid)
                if actual != expected:
                    raise ValueError("profile source parent changed")
        check_parents()
        entries = binding["entries"]
        archive = tempfile.TemporaryFile(dir="/var/tmp")
        shared_tmp = []
        try:
            with tarfile.open(fileobj=archive, mode="w") as target:
                def walk(parent, relative):
                    expected = entries[relative]
                    if source_identity(os.fstat(parent)) != expected:
                        raise ValueError("profile directory changed")
                    names = sorted(os.listdir(parent))
                    children = sorted(name for name in entries if name != "." and str(Path(name).parent) == relative)
                    actual = [str(Path(relative) / name) for name in names]
                    if actual != children:
                        raise ValueError("profile bundle inventory changed")
                    for name, path in zip(names, actual):
                        approved = entries[path]
                        child = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent)
                        try:
                            info = os.fstat(child)
                            if stat.S_ISDIR(info.st_mode):
                                member = tarfile.TarInfo(path)
                                member.type, member.mode = tarfile.DIRTYPE, stat.S_IMODE(info.st_mode)
                                target.addfile(member)
                                walk(child, path)
                            elif stat.S_ISREG(info.st_mode) and info.st_nlink == 1:
                                with os.fdopen(os.dup(child), "rb") as source:
                                    digest = hashlib.file_digest(source, "sha256").hexdigest()
                                    if source_identity(info, digest) != approved:
                                        raise ValueError("profile source changed")
                                    source.seek(0)
                                    member = tarfile.TarInfo(path)
                                    member.size, member.mode = info.st_size, stat.S_IMODE(info.st_mode)
                                    target.addfile(member, source)
                                    if path == "provision-tmp-paths":
                                        source.seek(0)
                                        shared_tmp.extend(source.read().decode().splitlines())
                                if source_identity(os.fstat(child), digest) != approved:
                                    raise ValueError("profile source changed during capture")
                            else:
                                raise ValueError("unsafe profile bundle source")
                        finally:
                            os.close(child)
                    if source_identity(os.fstat(parent)) != expected or sorted(os.listdir(parent)) != names:
                        raise ValueError("profile directory changed during capture")
                walk(fd, ".")
                for name, source in sorted(binding.get("sources", {}).items()):
                    if name in entries:
                        raise ValueError("additional provision source collides with package")
                    capture_additional_source(target, name, source)
            check_parents()
            archive.seek(0)
            return archive, shared_tmp
        except BaseException:
            archive.close()
            raise
    finally:
        os.close(fd)


def capture(mode, profile, command):
    pdeath(os.getppid())
    with os.fdopen(int(os.environ["SUBYARD_METADATA_FD"])) as metadata:
        request = json.load(metadata)
    binding = request["input"]["profileBinding"]
    if Path(binding["root"]).name != profile or not re.fullmatch(r"[a-zA-Z0-9_-]+", profile):
        raise ValueError("invalid bound profile")
    archive, shared_tmp = capture_bundle(binding)
    environment = binding["environment"]
    env_args = []
    for key, value in sorted(environment.items()):
        if not re.fullmatch(r"[a-zA-Z_][a-zA-Z0-9_]*", key) or "\0" in value:
            raise ValueError("invalid profile environment")
        env_args.extend(["--env", key + "=" + value])
    separator = command.index("--")
    owner = os.getpid()
    if mode == "apply":
        # Finish a package installation that an interrupted hook left half done.
        guard = Path(__file__).with_name("guest-work.sh").read_text()
        repair = subprocess.run([*command[:separator + 1], "bash", "-c", guard, "subyard-guest-work", "true"],
                                stdin=subprocess.DEVNULL, preexec_fn=lambda: pdeath(owner))
        if repair.returncode:
            return code(repair.returncode)
    command[separator:separator] = env_args
    command[-2] = json.dumps(shared_tmp)
    process = subprocess.Popen(command, stdin=subprocess.PIPE, stderr=subprocess.PIPE,
                               preexec_fn=lambda: pdeath(owner))
    cancelled = 0
    def interrupted(signum, _frame):
        nonlocal cancelled
        cancelled = signum
        # Incus passes this on, and the guest ends the hook's whole PID namespace.
        # A kill here would return before that has happened.
        if process.poll() is None:
            process.terminate()
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGINT, interrupted)
    signal.signal(signal.SIGHUP, interrupted)
    def send():
        try:
            while block := archive.read(65536):
                process.stdin.write(block)
            process.stdin.flush()
            # Keep stdin open until the guest operation completes.
        except (BrokenPipeError, ValueError):
            pass
        finally:
            archive.close()
    sender = threading.Thread(target=send, daemon=True)
    sender.start()
    retained = bytearray()
    truncated = False
    while block := process.stderr.read(65536):
        space = 65536 - len(retained)
        retained.extend(block[:space])
        truncated |= len(block) > space
    status = code(process.wait())
    if cancelled:
        status = 128 + cancelled
    try:
        process.stdin.close()
    except BrokenPipeError:
        pass
    sender.join()
    if mode != "check" or status not in (0, 10):
        sys.stderr.buffer.write(retained)
    if truncated and (mode != "check" or status not in (0, 10)):
        print("provision: stderr truncated at 64 KiB", file=sys.stderr)
    if mode == "check" and status in (0, 10):
        print("converged" if status == 0 else "changed")
        status = 0
    return status


def main():
    action, *args = sys.argv[1:]
    if action == "inside":
        inside()
        return 0
    if action == "worker":
        return worker(args[0], int(args[1]), int(args[2]), int(args[3]), json.loads(args[4]), json.loads(args[5]), args[6:])
    if action == "capture":
        return capture(args[0], args[1], args[2:])
    if action == "launch":
        return launch(globals().get("_SOURCE") or Path(__file__).read_text(), args[0], args[1], args[2:])
    raise ValueError("unknown producer operation")


if __name__ == "__main__":
    try:
        # Captured before fork: the child checks the actual launcher relationship.
        launcher = os.getpid()
        sys.exit(main())
    except (OSError, ValueError, KeyError, tarfile.TarError) as error:
        report_failure(error)
        sys.exit(125)
