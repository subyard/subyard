#!/usr/bin/env python3
"""Best-effort periodic Cargo target trim; never traverse links or devices."""
import argparse
import errno
import fcntl
import os
import re
import stat
import time

SIGNATURE = "Signature: 8a477f597d28d172789f06886806bc55"
DIRECTORY_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
# Cargo holds these flock locks while it builds a profile directory; a separate
# build-dir holds only the build lock.
LOCKS = (".cargo-lock", ".cargo-build-lock", ".cargo-artifact-lock")
AGE_SOURCES = (".fingerprint", "deps", "incremental", "build")
MAX_DEPTH = 6


def limit_bytes(value):
    match = re.fullmatch(r"([1-9][0-9]*)([KMGT]?)", value)
    if not match:
        raise argparse.ArgumentTypeError("limit must be a positive integer with optional K/M/G/T suffix")
    return int(match[1]) * 1024 ** ("", "K", "M", "G", "T").index(match[2])


def lstat(name, parent):
    return os.stat(name, dir_fd=parent, follow_symlinks=False)


def open_directory(name, parent, device):
    """Open a same-device child directory, or return None."""
    info = lstat(name, parent)
    if not stat.S_ISDIR(info.st_mode) or info.st_dev != device:
        return None
    directory = os.open(name, DIRECTORY_FLAGS, dir_fd=parent)
    opened = os.fstat(directory)
    if (opened.st_dev, opened.st_ino) != (info.st_dev, info.st_ino):
        os.close(directory)
        return None
    return directory


def children(directory):
    try:
        return sorted(os.listdir(directory))
    except OSError:
        return []


def is_cargo_target(directory):
    try:
        if not stat.S_ISREG(lstat("CACHEDIR.TAG", directory).st_mode):
            return False
        tag = os.open("CACHEDIR.TAG", os.O_RDONLY | os.O_NOFOLLOW, dir_fd=directory)
        try:
            text = os.read(tag, 512).decode("utf-8", "replace")
        finally:
            os.close(tag)
    except OSError:
        return False
    return text.startswith(SIGNATURE) and "created by cargo" in text


def walk(path, directory, device, depth):
    if is_cargo_target(directory):
        yield path, os.dup(directory)
        return
    if depth >= MAX_DEPTH:
        return
    for name in children(directory):
        try:
            child = open_directory(name, directory, device)
        except OSError:
            continue
        if child is None:
            continue
        try:
            yield from walk(os.path.join(path, name), child, device, depth + 1)
        finally:
            os.close(child)


def discover(root):
    """Yield (path, fd, device) of Cargo target directories below root; the caller closes fd."""
    try:
        root_fd = os.open(root, DIRECTORY_FLAGS)
    except FileNotFoundError:
        return
    except OSError as error:
        # A linked or unreadable root is skipped; the other roots are still trimmed.
        print("cargo target trim: skipping root {}: {}".format(root, error.strerror), flush=True)
        return
    try:
        device = os.fstat(root_fd).st_dev
        for path, directory in walk(root, root_fd, device, 0):
            yield path, directory, device
    finally:
        os.close(root_fd)


def usage(directory, device, seen):
    """Allocated bytes below an open directory, counting each inode once."""
    total = 0
    for name in children(directory):
        try:
            info = lstat(name, directory)
        except OSError:
            continue
        if info.st_dev != device or (info.st_dev, info.st_ino) in seen:
            continue
        seen.add((info.st_dev, info.st_ino))
        total += info.st_blocks * 512
        if stat.S_ISDIR(info.st_mode):
            try:
                child = open_directory(name, directory, device)
            except OSError:
                continue
            if child is not None:
                try:
                    total += usage(child, device, seen)
                finally:
                    os.close(child)
    return total


def age(unit, device):
    """Newest mtime of the unit and Cargo's per-build directories and their entries."""
    newest = os.fstat(unit).st_mtime
    for name in AGE_SOURCES:
        try:
            directory = open_directory(name, unit, device)
        except OSError:
            continue
        if directory is None:
            continue
        try:
            newest = max(newest, os.fstat(directory).st_mtime)
            for entry in children(directory):
                try:
                    newest = max(newest, lstat(entry, directory).st_mtime)
                except OSError:
                    continue
        finally:
            os.close(directory)
    return newest


def has_lock(directory):
    return any(entry in LOCKS for entry in children(directory))


def units(target, device):
    """Yield relative paths of profile directories ([<triple>/]<profile>) holding a Cargo lock."""
    for name in children(target):
        try:
            child = open_directory(name, target, device)
        except OSError:
            continue
        if child is None:
            continue
        try:
            if has_lock(child):
                yield name
                continue
            for nested in children(child):
                try:
                    grandchild = open_directory(nested, child, device)
                except OSError:
                    continue
                if grandchild is None:
                    continue
                try:
                    if has_lock(grandchild):
                        yield os.path.join(name, nested)
                finally:
                    os.close(grandchild)
        finally:
            os.close(child)


def open_unit(target, relative, device):
    """Open target/relative through same-device, non-link directories, or return None."""
    directory = os.dup(target)
    for part in relative.split(os.sep):
        try:
            child = open_directory(part, directory, device)
        finally:
            os.close(directory)
        if child is None:
            return None
        directory = child
    return directory


def lock(unit):
    """Take every present Cargo lock without waiting; return their fds, or None if one is busy."""
    held = []
    try:
        for name in LOCKS:
            try:
                # O_NONBLOCK: a FIFO in place of a lock must not stall the service.
                handle = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=unit)
            except FileNotFoundError:
                continue
            held.append(handle)
            if not stat.S_ISREG(os.fstat(handle).st_mode):
                raise OSError(errno.EINVAL, "lock is not a regular file")
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        return held
    except BaseException as error:
        for handle in held:
            os.close(handle)
        if isinstance(error, BlockingIOError):
            return None
        raise


def remove_contents(directory, device, keep=()):
    """Delete entries below an open directory without following links; return error count."""
    errors = 0
    for name in children(directory):
        if name in keep:
            continue
        try:
            info = lstat(name, directory)
            if info.st_dev != device:
                continue
            if stat.S_ISDIR(info.st_mode):
                child = open_directory(name, directory, device)
                if child is None:
                    continue
                try:
                    errors += remove_contents(child, device)
                finally:
                    os.close(child)
                os.rmdir(name, dir_fd=directory)
            else:
                os.unlink(name, dir_fd=directory)
        except FileNotFoundError:
            continue
        except OSError:
            errors += 1
    return errors


def trim(roots, limit):
    # Cargo refreshes fingerprints and outputs on each build. Keep two hours of
    # margin, measured before scanning, and skip units changed during this trim.
    cutoff = time.time() - 2 * 3600
    seen = set()
    total = 0
    targets = []
    candidates = []
    summary = {"busy": 0, "fresh": 0, "changed": 0, "errors": 0, "removed": 0, "freed": 0}
    try:
        for root in roots:
            for path, target, device in discover(root):
                targets.append((target, device))
                total += os.fstat(target).st_blocks * 512 + usage(target, device, seen)
                for relative in units(target, device):
                    try:
                        unit = open_unit(target, relative, device)
                    except OSError:
                        continue
                    if unit is None:
                        continue
                    try:
                        candidates.append((age(unit, device), path, relative, len(targets) - 1))
                    finally:
                        os.close(unit)
        if total > limit:
            for mtime, _, relative, index in sorted(candidates):
                if total <= limit * 4 // 5:
                    break
                if mtime > cutoff:
                    summary["fresh"] += 1
                    continue
                target, device = targets[index]
                try:
                    freed = trim_unit(target, relative, device, mtime, summary)
                except OSError:
                    summary["errors"] += 1
                    continue
                total -= freed
                summary["freed"] += freed
    finally:
        for target, _ in targets:
            os.close(target)
    print("cargo target trim: {} targets, {} units, usage {} of limit {}; trimmed {} units, freed {}; "
          "skipped {} busy, {} fresh, {} changed; {} errors".format(
              len(targets), len(candidates), total, limit, summary["removed"], summary["freed"],
              summary["busy"], summary["fresh"], summary["changed"], summary["errors"]), flush=True)
    return summary


def trim_unit(target, relative, device, mtime, summary):
    """Delete one unlocked, unchanged unit's contents, keeping its locks; return freed bytes."""
    unit = open_unit(target, relative, device)
    if unit is None:
        return 0
    try:
        held = lock(unit)
        if held is None:
            summary["busy"] += 1
            return 0
        try:
            if age(unit, device) != mtime:
                summary["changed"] += 1
                return 0
            before = usage(unit, device, set())
            errors = remove_contents(unit, device, keep=LOCKS)
            summary["errors"] += errors
            summary["removed"] += errors == 0
            return before - usage(unit, device, set())
        finally:
            for handle in held:
                os.close(handle)
    finally:
        os.close(unit)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--validate", action="store_true")
    parser.add_argument("limit", type=limit_bytes)
    parser.add_argument("roots", nargs="+")
    args = parser.parse_args()
    if not args.validate:
        trim(args.roots, args.limit)
