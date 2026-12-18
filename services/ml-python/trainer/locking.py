"""POSIX advisory training lock; process exit releases it automatically."""
import fcntl

from config import TRAIN_LOCK_FILE


def try_acquire():
    handle = TRAIN_LOCK_FILE.open("a+")
    try:
        fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        handle.close()
        return None
    except BaseException:
        handle.close()
        raise
    return handle


def is_locked():
    try:
        handle = try_acquire()
    except OSError:
        return True  # Unknown lock state; refuse overlapping work.
    if handle is None:
        return True
    handle.close()
    return False
