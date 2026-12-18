"""Unit-test launcher shutdown without signaling any actual process."""
import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

spec = importlib.util.spec_from_file_location(
    "service_pid", Path(__file__).with_name("service-pid.py")
)
launcher = importlib.util.module_from_spec(spec)
spec.loader.exec_module(launcher)


class ServicePidTests(unittest.TestCase):
    def test_verified_receipt(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "music.pid"
            boot = "10000000-1000-1000-1000-100000000000"
            poll = Mock()
            poll.poll.return_value = [(40, 1)]
            with (
                patch.object(launcher, "identity", return_value=(boot, "1234", 1000)) as identity,
                patch.object(launcher.os, "geteuid", return_value=1000),
                patch.object(launcher.os, "pidfd_open", return_value=40),
                patch.object(launcher.os, "close") as close,
                patch.object(launcher.signal, "pidfd_send_signal") as notify,
                patch.object(launcher.select, "poll", return_value=poll),
            ):
                launcher.record(path, 2000)
                self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                self.assertEqual(launcher.inspect(path, "stop"), 0)
                notify.assert_called_once_with(40, launcher.signal.SIGTERM)
                notify.reset_mock()
                identity.return_value = (boot, "1235", 1000)
                self.assertEqual(launcher.inspect(path, "stop"), 1)
                notify.assert_not_called()
                self.assertEqual(close.call_count, 2)


if __name__ == "__main__":
    unittest.main()
