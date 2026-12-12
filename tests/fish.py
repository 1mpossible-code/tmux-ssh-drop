#!/usr/bin/env python3
"""Test Fish dispatch without installing the function or making SSH connections."""
import errno
import os
from pathlib import Path
import pty
import select
import shutil
import signal
import subprocess
import tempfile
import time


FUNCTION = Path(__file__).resolve().parents[1] / 'fish' / 'ssh.fish'
HOST = 'devbox'


def run_pty(argv, env):
    pid, fd = pty.fork()
    if pid == 0:
        os.execve(argv[0], argv, env)
    deadline = time.monotonic() + 5
    try:
        while time.monotonic() < deadline:
            if not select.select([fd], [], [], max(0, deadline - time.monotonic()))[0]:
                break
            try:
                if not os.read(fd, 8192):
                    break
            except OSError as error:
                if error.errno != errno.EIO:
                    raise
                break
        else:
            raise TimeoutError('Fish did not exit')
        if time.monotonic() >= deadline:
            raise TimeoutError('Fish did not exit')
    except BaseException:
        os.kill(pid, signal.SIGKILL)
        raise
    finally:
        os.close(fd)
        _, status = os.waitpid(pid, 0)
    assert os.waitstatus_to_exitcode(status) == 23, status


def main(root):
    fish = shutil.which('fish')
    assert fish, 'Fish is required'
    log = root / 'argv'
    env = dict(os.environ, PATH=f'{root}:/usr/bin:/bin', TERM='xterm-256color', SSH_TEST_LOG=str(log),
               XDG_CONFIG_HOME=str(root))
    env.pop('ssh_drop_hosts', None)
    for name in ['ssh', 'ssh-drop']:
        prog = root / name
        prog.write_text(f'#!/bin/sh\nprintf "%s\\0" "{name}" "$@" > "$SSH_TEST_LOG"\nexit 23\n')
        prog.chmod(0o700)

    def check(args, expected, *, tty=True, interactive=True, prefix='set ssh_drop_hosts devbox second-box; ', dispatch='ssh'):
        log.unlink(missing_ok=True)
        opts = ['-i'] if interactive else []
        command = f'source "$argv[1]"; set -e argv[1]; {prefix}{dispatch} $argv'
        argv = [fish, '--no-config', *opts, '-c', command, '--', str(FUNCTION), *args]
        if tty:
            run_pty(argv, env)
        else:
            result = subprocess.run(argv, env=env, stdin=subprocess.DEVNULL, capture_output=True, timeout=5)
            assert result.returncode == 23, result.stderr
        assert log.read_bytes() == b'\0'.join(item.encode() for item in [expected, *args]) + b'\0', args

    check([HOST], 'ssh', prefix='')
    check([HOST], 'ssh-drop')
    check(['second-box'], 'ssh-drop')
    check(['second-box', 'hostname'], 'ssh')
    check([HOST, 'echo spaced', ''], 'ssh')
    check(['-v', HOST], 'ssh')
    check(['-V'], 'ssh')
    check(['--', HOST], 'ssh')
    check(['another-host'], 'ssh')
    check([HOST], 'ssh', tty=False)
    check([HOST], 'ssh', interactive=False)
    check([HOST], 'ssh', dispatch='command ssh')
    check(['second-box'], 'ssh', dispatch='command ssh')
    check(['another-host'], 'ssh-drop', prefix='set ssh_drop_hosts another-host; ')
    (root / 'ssh-drop').unlink()
    check([HOST], 'ssh')
    print('Fish routing and argument preservation passed')


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as directory:
        main(Path(directory))
