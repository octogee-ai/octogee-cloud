"""Hold the fixture through every child, including independent sessions."""

from contextlib import contextmanager
import fcntl
import sys


@contextmanager
def lease(path):
    with open(path, "a") as guard:
        fcntl.flock(guard, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # Never explicitly unlock. Children share this open file description.
        yield (guard.fileno(),)


if __name__ == "__main__":
    try:
        with lease(sys.argv[1]):
            pass
    except BlockingIOError:
        sys.exit(1)
