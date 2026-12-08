from contextlib import redirect_stderr
import io
import subprocess
import unittest
from unittest.mock import patch

from tests.component import run_generation_e2e as e2e


class FixtureCleanupTests(unittest.TestCase):
    def test_teardown_does_not_replace_scenario_exit_code(self):
        for scenario_status in (0, 7):
            with self.subTest(scenario_status=scenario_status), redirect_stderr(io.StringIO()) as stderr, \
                    patch.object(e2e.subprocess, "check_output", return_value="fixture-container\n"), \
                    patch.object(e2e, "run_fixture", return_value=scenario_status), \
                    patch.object(e2e.subprocess, "run", return_value=subprocess.CompletedProcess([], 125)) as run:
                self.assertEqual(e2e.main(), scenario_status)
                run.assert_called_once_with(("podman", "rm", "-f", "fixture-container"), check=False, timeout=30)
                self.assertIn("fixture cleanup exited 125", stderr.getvalue())
