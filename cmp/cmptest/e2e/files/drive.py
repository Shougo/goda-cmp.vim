#!/usr/bin/env python3
"""Drive a real Vim in a pseudo terminal with a list of key strings.

usage: drive.py VIM VIMRC FILE STEPS_JSON

STEPS_JSON is a list of [keys, seconds_to_wait]. The pty is drained all the
time, until Vim is gone, so that it never blocks on output. When the driver
itself is stuck, it ends with its stack. Exit status 0 when Vim ended.
"""
import faulthandler, fcntl, json, os, pty, select, struct, sys, termios, time


def main():
    vim, vimrc, path, steps = sys.argv[1], sys.argv[2], sys.argv[3], json.loads(sys.argv[4])
    # Not the timeout of go test, which does not tell where this waits.
    faulthandler.dump_traceback_later(60 + sum(wait for _, wait in steps), exit=True)
    pid, fd = pty.fork()
    if pid == 0:
        os.environ["TERM"] = "xterm-256color"
        os.execvp(vim, [vim, "-u", vimrc, "-i", "NONE", "-N", path])
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", 30, 100, 0, 0))

    def drain(seconds):
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            r, _, _ = select.select([fd], [], [], 0.05)
            if r:
                try:
                    if not os.read(fd, 65536):
                        return False
                except OSError:
                    return False
        return True

    alive = drain(1.5)  # startup, plugin start
    for keys, wait in steps:
        if not alive:
            break
        os.write(fd, keys.encode())
        alive = drain(wait)
    if alive:
        os.write(fd, b"\x1b:qa!\r")
        drain(1.0)
    try:
        os.kill(pid, 9)
    except OSError:
        pass
    # On macOS, a process does not end, even when killed, until the output it
    # left in the pty is read: go on reading it while waiting.
    end = time.monotonic() + 10
    while os.waitpid(pid, os.WNOHANG)[0] == 0:
        if time.monotonic() > end:
            sys.exit("the Vim killed does not end")
        if not drain(0.05):
            time.sleep(0.05)


main()
