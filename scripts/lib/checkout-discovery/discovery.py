"""Discover the mandatory project folder and the nested Git working-tree roots.

discover reads project metadata and probes each project's src through open directory
descriptors and O_NOFOLLOW; Git runs in that held directory. nested_repositories
walks below src and only suggests paths: include_known verifies them. Directory
symlinks and .git contents are never traversed. Ignore files and repository
nesting do not prune the walk; only the SKIPPED directory names do.
"""

from dataclasses import dataclass, field
import json
import os
import random
import stat
import subprocess
import time

# Dependencies and caches. A repository inside them is not found.
SKIPPED = {".git", ".cache", "node_modules", "vendor", ".venv", "venv", "__pycache__"}
# Seconds for project discovery and the walk of one periodic run.
NESTED_BUDGET = 45


@dataclass
class Root:
    path: str
    name: str
    kind: str
    # Git-resolved absolute Git and common directories; empty unless kind is git.
    git_dir: str = ""
    common_dir: str = ""


@dataclass
class Project:
    project_id: str
    name: str
    root: str
    roots: list = field(default_factory=list)


@dataclass
class Scan:
    projects: list = field(default_factory=list)
    errors: list = field(default_factory=list)
    warnings: list = field(default_factory=list)
    workspaces: str = ""
    identity: tuple = ()


class ScanLimit(Exception):
    pass


# Optional owner-built, read-only projection for init's missing-metadata step.
# Actual registration never supplies it; publication and normal native readback
# must match the captured projected catalog before any hook is authorized.
metadata_projection = None


def _open_dir(path, parent=None):
    return os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)


def _same_directory(path, fd):
    try:
        expected = os.stat(path, follow_symlinks=False)
        actual = os.fstat(fd)
        return (stat.S_ISDIR(expected.st_mode) and os.path.realpath(path) == path
                and (expected.st_dev, expected.st_ino) == (actual.st_dev, actual.st_ino))
    except OSError:
        return False


def _git_probe(path, fd, marker, deadline):
    """Return the root kind and, for git, where Git itself resolves the repository.

    Git applies core.worktree, core.bare, includes, gitfiles and symlinks, so the
    resolved directories capture every redirection without reading config here.
    """
    unknown = ("unknown", "", "")
    if not _same_directory(path, fd):
        return unknown
    environment = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    environment.update({"LC_ALL": "C", "GIT_OPTIONAL_LOCKS": "0", "GIT_TERMINAL_PROMPT": "0"})
    try:
        remaining = min(3.0, deadline - time.monotonic())
        if remaining <= 0:
            raise ScanLimit("time")
        probe = subprocess.run(["git", "rev-parse", "--path-format=absolute", "--show-toplevel",
                                "--absolute-git-dir", "--git-common-dir"],
                               cwd="/proc/self/fd/" + str(fd), pass_fds=(fd,),
                               env=environment, capture_output=True, timeout=remaining)
        if not _same_directory(path, fd):
            return unknown
        if probe.returncode == 0:
            prefix = os.fsencode(path) + b"\n"
            if not probe.stdout.startswith(prefix):
                return ("folder", "", "")
            dirs = _split_git_dirs(probe.stdout[len(prefix):])
            return ("git",) + dirs if dirs else unknown
        if not marker and probe.stderr.startswith(b"fatal: not a git repository"):
            return ("folder", "", "")
    except (OSError, subprocess.TimeoutExpired):
        pass
    return unknown


def _split_git_dirs(output):
    """Split "<git dir>\\n<common dir>\\n"; paths may themselves contain newlines."""
    if not output.endswith(b"\n"):
        return None
    body = output[:-1]
    splits = [(body[:index], body[index + 1:]) for index, byte in enumerate(body)
              if byte == 0x0A and body[:index].startswith(b"/") and body[index + 1:].startswith(b"/")]
    same = [split for split in splits if split[0] == split[1]]
    if not same:
        same = [split for split in splits if all(os.path.isdir(path) for path in split)]
    return tuple(os.fsdecode(path) for path in same[0]) if len(same) == 1 else None


def observe_root(path, deadline):
    """Probe one known path without traversal; returns (kind, git_dir, common_dir)."""
    try:
        if os.path.realpath(path) != path:
            return ("unknown", "", "")
        fd = _open_dir(path)
        try:
            try:
                os.stat(".git", dir_fd=fd, follow_symlinks=False)
                marker = True
            except FileNotFoundError:
                marker = False
            return _git_probe(path, fd, marker, deadline)
        finally:
            os.close(fd)
    except (OSError, ScanLimit):
        return ("unknown", "", "")


def verify_root(root, deadline):
    """Recheck the filesystem fact immediately before applying its metadata."""
    kind, git_dir, common_dir = observe_root(root.path, deadline)
    if kind != root.kind:
        return False
    return not root.git_dir or (git_dir, common_dir) == (root.git_dir, root.common_dir)


def verify_missing(scan, path):
    """Require ENOENT below the same workspace boundary; never follow symlinks."""
    return absence(scan, path) is True


def absence(scan, path):
    """True for ENOENT below the scan's workspace boundary (same device and inode), False
    when the whole path opens as directories, None when neither is verifiable."""
    if not path.startswith(scan.workspaces + "/") or os.path.normpath(path) != path:
        return None
    fd = None
    try:
        fd = _open_dir(scan.workspaces)
        current = os.fstat(fd)
        if ((current.st_dev, current.st_ino) != scan.identity
                or not _same_directory(scan.workspaces, fd)):
            return None
        ancestor = scan.workspaces
        for name in os.path.relpath(path, scan.workspaces).split("/"):
            try:
                child = _open_dir(name, fd)
            except FileNotFoundError:
                return True if _same_directory(ancestor, fd) else None
            os.close(fd)
            fd = child
            ancestor = os.path.join(ancestor, name)
        return False if _same_directory(path, fd) else None
    except OSError:
        return None
    finally:
        if fd is not None:
            os.close(fd)


def discover(workspaces, deadline=None, max_entries=1000000):
    """Report each registered project with its src root; nested repositories are not searched."""
    workspaces = os.path.abspath(workspaces)
    projected = {}
    if metadata_projection is not None:
        for target in metadata_projection["missingMetadata"]:
            payload = json.loads(target["payload"])
            root = os.path.join(workspaces, payload["projectId"])
            if (target["root"] != root or os.path.dirname(root) != workspaces
                    or payload.get("schema") != 1 or root in projected):
                raise ValueError("invalid projected project metadata")
            projected[root] = target["payload"].encode()
    scan = Scan(workspaces=workspaces)
    deadline = deadline if deadline is not None else time.monotonic() + 20.0
    entries_left = max_entries

    def check():
        nonlocal entries_left
        entries_left -= 1
        if entries_left < 0:
            raise ScanLimit("entry")
        if time.monotonic() >= deadline:
            raise ScanLimit("time")

    def entries(fd):
        with os.scandir(fd) as iterator:
            for item in iterator:
                check()
                yield item.name, item.is_dir(follow_symlinks=False)

    def add_root(project, fd):
        path = project.root
        try:
            check()
            if not _same_directory(path, fd):
                raise OSError("directory changed")
            try:
                os.stat(".git", dir_fd=fd, follow_symlinks=False)
                marker = True
            except FileNotFoundError:
                marker = False
            kind, git_dir, common_dir = _git_probe(path, fd, marker, deadline)
            project.roots.append(Root(path, project.name, kind, git_dir, common_dir))
            if kind == "unknown":
                scan.errors.append("Git root could not be verified: " + path)
        except OSError:
            scan.errors.append("Project root changed or cannot be read: " + path)
        finally:
            os.close(fd)

    try:
        check()
        if os.path.realpath(workspaces) != workspaces:
            raise OSError("workspace boundary is a symlink")
        base_fd = _open_dir(workspaces)
        identity = os.fstat(base_fd)
        scan.identity = (identity.st_dev, identity.st_ino)
        try:
            for project_id, is_directory in entries(base_fd):
                if not is_directory:
                    continue
                check()
                try:
                    project_fd = _open_dir(project_id, base_fd)
                except OSError:
                    scan.errors.append("Project directory is inaccessible: " + project_id)
                    continue
                try:
                    try:
                        metadata_fd = os.open(".subyard-meta.json", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                                              dir_fd=project_fd)
                    except FileNotFoundError:
                        raw = projected.get(os.path.join(workspaces, project_id))
                        if raw is None:
                            continue
                        metadata_fd = None
                    try:
                        if metadata_fd is not None:
                            with os.fdopen(metadata_fd, "rb") as source:
                                if not stat.S_ISREG(os.fstat(source.fileno()).st_mode):
                                    raise ValueError()
                                raw = source.read(65537)
                        metadata = json.loads(raw) if len(raw) <= 65536 else None
                        if (not isinstance(metadata, dict) or type(metadata.get("schema")) is not int
                                or metadata["schema"] != 1 or metadata.get("projectId") != project_id
                                or not isinstance(metadata.get("name"), str) or not metadata["name"].strip()):
                            raise ValueError()
                    except (OSError, ValueError, RecursionError):
                        scan.errors.append("Invalid project metadata: " + project_id)
                        continue
                    root = os.path.join(workspaces, project_id, "src")
                    project = Project(project_id, metadata["name"], root)
                    scan.projects.append(project)
                    try:
                        root_fd = _open_dir("src", project_fd)
                    except FileNotFoundError:
                        scan.warnings.append("Project root is missing; existing records are retained: " + root)
                        continue
                    except OSError:
                        scan.errors.append("Project root is inaccessible or a symlink: " + root)
                        continue
                    add_root(project, root_fd)
                except OSError:
                    scan.errors.append("Project scan failed: " + project_id)
                finally:
                    os.close(project_fd)
        finally:
            os.close(base_fd)
    except ScanLimit as error:
        scan.errors.append("Workspace discovery " + str(error) + " limit reached; expected repository set is incomplete")
    except OSError:
        scan.errors.append("Workspace directory is unavailable or changed during discovery")
    return scan


def path_warning(text, paths):
    """One line for all paths: a container storage directory can hold hundreds of unreadable ones."""
    return [f"{text}: {len(paths)}, such as {', '.join(sorted(paths)[:3])}"] if paths else []


def nested_repositories(scan, deadline):
    """Walk below each project's src; returns the repository paths found and warnings.

    The order is random, so a walk cut off at the deadline reaches other directories in the
    next run. A path that is missing here was not proven absent: only absence() decides that.
    A repository that Git could not verify only warns, so it does not stop the cleanup of others.
    """
    found, unreadable, broken, warnings = [], [], [], []

    def failed(error):
        # A directory deleted during the walk needs no attention.
        if not isinstance(error, FileNotFoundError):
            unreadable.append(error.filename)

    roots = [project.root for project in random.sample(scan.projects, len(scan.projects)) if project.roots]
    for root, (path, names, files) in ((root, item) for root in roots for item in os.walk(root, onerror=failed)):
        if time.monotonic() >= deadline:
            warnings.append("Search for nested repositories reached its time limit; the next run searches again")
            break
        if path != root and (".git" in names or ".git" in files):
            kind = observe_root(path, deadline)[0]
            if kind != "folder":
                (found if kind == "git" else broken).append(path)
        names[:] = [name for name in names if name not in SKIPPED]
        random.shuffle(names)
    return found, (warnings + path_warning("Directories that cannot be searched for repositories", unreadable)
                   + path_warning("Repositories that Git could not verify", broken))


def include_known(scan, paths, deadline):
    """Validate registry facts without enumerating the files below known roots."""
    for project in scan.projects:
        if not project.roots:
            continue
        known = {root.path for root in project.roots}
        for path in sorted(set(paths)):
            if path in known or not path.startswith(project.root + "/"):
                continue
            if os.path.normpath(path) != path:
                scan.errors.append("Invalid known checkout path")
                continue
            if verify_missing(scan, path):
                continue
            kind, git_dir, common_dir = observe_root(path, deadline)
            root = Root(path, os.path.relpath(path, project.root), kind, git_dir, common_dir)
            if kind == "git":
                project.roots.append(root)
            elif kind == "folder":
                # Losing .git is not deletion evidence; keep native data intact.
                scan.warnings.append("Known checkout lost Git metadata; record is retained: " + path)
            else:
                project.roots.append(root)
                scan.errors.append("Known Git root could not be verified: " + path)
