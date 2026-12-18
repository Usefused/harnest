"""Release-platform contracts for Studio subprocess cleanup."""

from pathlib import Path
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "studio/src"))
from harnest_builder.processes import terminate_tree


class StudioPlatformTests(unittest.TestCase):
    """Keep platform-specific primitives behind tested ownership boundaries."""

    def test_windows_cleanup_targets_the_owned_process_tree(self):
        """Cancellation includes native CLI descendants, without invoking a shell."""
        with patch("harnest_builder.processes.subprocess.run") as run:
            with patch("harnest_builder.processes.os.name", "nt"):
                terminate_tree(2345)
        self.assertEqual(run.call_args.args[0], ["taskkill", "/PID", "2345", "/T", "/F"])
        self.assertNotIn("shell", run.call_args.kwargs)
