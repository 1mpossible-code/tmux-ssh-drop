#!/usr/bin/env python3
"""Opt-in live regression against a test host with OpenSSH and tmux.

Usage: python3 tests/pinned-upload.py HOST ./bin/ssh-drop-pinned
Creates and removes scratch tmux sessions and test files on both machines.
"""
import errno
import fcntl
import os
from pathlib import Path
import pty
import re
import select
import shlex
import signal
import struct
import subprocess as sp
import sys
import tempfile
import termios
import time
import uuid
import zlib

HOST, BINARY = sys.argv[1:]
BINARY = str(Path(BINARY).resolve())
TAG = 'ssh-drop-pin-test-' + uuid.uuid4().hex[:12]
SCRATCH = '/tmp/' + TAG
TMUX = ['tmux', '-L', TAG, '-f', '/dev/null']
SSH = ['/usr/bin/ssh', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=5', '--', HOST]
BEGIN, END = b'\x1b[200~', b'\x1b[201~'


def call(argv):
    return sp.check_output(argv, timeout=8)


def remote(*args):
    return call([*SSH, shlex.join(args)])


def local(*args):
    return call([*TMUX, *args])


def bytes_in(fd, marker, timeout=6):
    data = bytearray()
    stop = time.monotonic() + timeout
    while marker not in data and (left := stop - time.monotonic()) > 0:
        if not select.select([fd], [], [], left)[0]:
            break
        try:
            data.extend(os.read(fd, 65536))
        except OSError as error:
            if error.errno != errno.EIO:
                raise
            break
    return bytes(data)


def image(path, padding=0):
    def chunk(kind, data):
        return struct.pack('!I', len(data)) + kind + data + struct.pack('!I', zlib.crc32(kind + data))

    with path.open('wb') as file:
        file.write(b'\x89PNG\r\n\x1a\n' + chunk(b'IHDR', struct.pack('!IIBBBBB', 1, 1, 8, 2, 0, 0, 0))
                   + chunk(b'IDAT', zlib.compress(b'\x00\x12\x34\x56')) + chunk(b'IEND', b''))
        if padding:
            file.truncate(padding)


def pause_transfer(wrapper_pid):
    stop = time.monotonic() + 5
    while time.monotonic() < stop:
        for row in call(['ps', '-ax', '-o', 'pid=,ppid=,command=']).decode().splitlines():
            pid, parent, command = row.strip().split(None, 2)
            if int(parent) == wrapper_pid and 'ssh -T ' in command and 'mktemp -d /tmp/ssh-drop.' in command:
                try:
                    os.kill(int(pid), signal.SIGSTOP)
                    return int(pid)
                except ProcessLookupError:
                    pass
    raise AssertionError('Could not pause the real upload SSH process')


def recorders():
    return tuple(remote('cat', SCRATCH + '/' + name) for name in ('a', 'b'))


def uploaded_path(data, name):
    return re.search(rb'/tmp/ssh-drop\.[A-Za-z0-9]{8}/' + re.escape(name.encode()), data)


def ready_recorders():
    def capture(name):
        return f"stty raw -echo; printf '\\033[?2004hCAPTURE_READY'; cat > {SCRATCH}/{name}"

    remote(*TMUX, 'new-session', '-d', '-s', 'check', capture('a'))
    remote(*TMUX, 'split-window', '-d', '-t', 'check:0.0', capture('b'))


def expect_stable(fd, screenshot, cleanup):
    os.write(fd, BEGIN + os.fsencode(screenshot) + END)
    for _ in range(12):
        a, b = recorders()
        if found := uploaded_path(a, screenshot.name):
            path = found[0].decode()
            cleanup.add(path)
            assert a == BEGIN + found[0] + END and not b, (a, b)
            assert remote('cat', path) == screenshot.read_bytes()
            return
        time.sleep(.15)
    text = bytes_in(fd, b'Uploaded:', .5)
    if found := uploaded_path(text, screenshot.name):
        cleanup.add(found[0].decode())
    raise AssertionError(('stable pane got no paste', a, b, text[-1000:]))


def expect_invalidated(fd, pid, screenshot, cleanup, action):
    earlier = recorders()
    os.write(fd, BEGIN + os.fsencode(screenshot) + END)
    paused = pause_transfer(pid)
    try:
        if action == 'close pane':
            remote(*TMUX, 'kill-pane', '-t', 'check:0.0')
        else:
            remote(*TMUX, 'select-pane', '-t', 'check:0.1')
            if action == 'switch back':
                remote(*TMUX, 'select-pane', '-t', 'check:0.0')
        assert recorders() == earlier, 'a pane received input before transfer resumed'
    finally:
        os.kill(paused, signal.SIGCONT)
    notice = bytes_in(fd, screenshot.name.encode(), 15)
    found = uploaded_path(notice, screenshot.name)
    assert found and b'Uploaded: ' in notice, notice[-1500:]
    path = found[0].decode()
    cleanup.add(path)
    assert int(remote('wc', '-c', path).split()[0]) == screenshot.stat().st_size
    assert recorders() == earlier, 'a pane received the path after the target was invalidated'
    if action != 'close pane':
        remote(*TMUX, 'select-pane', '-t', 'check:0.0')


def expect_no_remote_tmux(fd, screenshot, cleanup):
    command = f"stty raw -echo; printf '\\033[?2004hDIRECT_READY'; cat > {SCRATCH}/direct"
    local('new-window', '-t', 'check:', 'exec ' + shlex.join([BINARY, HOST, command]))
    assert b'DIRECT_READY' in bytes_in(fd, b'DIRECT_READY'), 'direct SSH recorder did not start'
    os.write(fd, BEGIN + os.fsencode(screenshot) + END)
    notice = bytes_in(fd, screenshot.name.encode(), 10)
    found = uploaded_path(notice, screenshot.name)
    assert found and b'Uploaded: ' in notice, notice[-1500:]
    path = found[0].decode()
    cleanup.add(path)
    assert remote('cat', path) == screenshot.read_bytes()
    assert remote('cat', SCRATCH + '/direct') == b''


def main():
    os.environ.pop('TMUX', None)
    os.environ.pop('TMUX_PANE', None)
    os.environ.pop('SSH_AUTH_SOCK', None)
    os.environ['TERM'] = 'xterm-256color'
    remote('mkdir', '-m', '700', SCRATCH)
    child = fd = None
    cleanup = set()
    try:
        ready_recorders()
        attach = shlex.join([*TMUX, 'attach-session', '-t', 'check'])
        local('new-session', '-d', '-s', 'check', 'exec ' + shlex.join([BINARY, HOST, attach]))
        wrapper = int(local('display-message', '-p', '-t', 'check:0.0', '#{pane_pid}'))
        child, fd = pty.fork()
        if child == 0:
            fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack('HHHH', 35, 120, 0, 0))
            os.execvp('tmux', [*TMUX, 'attach-session', '-t', 'check'])
        assert b'CAPTURE_READY' in bytes_in(fd, b'CAPTURE_READY'), 'remote recorder did not start'
        with tempfile.TemporaryDirectory() as directory:
            picture = Path(directory) / f'{TAG}-stable.png'
            image(picture)
            expect_stable(fd, picture, cleanup)
            print('Stable target: only the original pane received the bracketed path', flush=True)
            for i, action in enumerate(['switch pane', 'switch back', 'close pane']):
                picture = Path(directory) / f'{TAG}-invalidate-{i}.png'
                image(picture, 16 << 20)
                expect_invalidated(fd, wrapper, picture, cleanup, action)
                print(f'{action}: file arrived, local path shown, neither pane got input', flush=True)
            assert b'@ssh-drop-' not in remote(*TMUX, 'show-hooks', '-g'), 'left temporary hooks installed'
            assert b'@ssh-drop-' not in remote(*TMUX, 'show-options', '-s'), 'left a temporary guard enabled'
            picture = Path(directory) / f'{TAG}-unverified.png'
            image(picture)
            expect_no_remote_tmux(fd, picture, cleanup)
            print('No remote tmux: file arrived, local path shown, SSH terminal got no input', flush=True)
    finally:
        sp.run([*TMUX, 'kill-server'], capture_output=True, timeout=5)
        if fd is not None:
            os.close(fd)
            os.waitpid(child, 0)
        sp.run([*SSH, shlex.join([*TMUX, 'kill-server'])], capture_output=True, timeout=8)
        for path in cleanup:
            remote('rm', '-f', path)
            remote('rmdir', str(Path(path).parent))
        remote('rm', '-rf', SCRATCH)


if __name__ == '__main__':
    main()
