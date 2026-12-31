#!/usr/bin/env python3
"""Offline checks for the Bits Code configuration installer."""

import contextlib
import copy
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("bits_install", Path(__file__).with_name("install.py"))
installer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(installer)


class InstallTests(unittest.TestCase):
    def setUp(self):
        self.current = {
            "repo_id": installer.REPO_ID,
            "org_id": 2,
            "updated_at": "2026-12-16T00:00:00Z",
            "snapshot_enabled": False,
            "setup_command": {
                "command": "existing setup",
                "egress": False,
                "mode": "custom",
                "environment": {"EXAMPLE": "private value"},
                "secret_keys": ["TOKEN"],
                "suppressed_keys": ["ORG_TOKEN"],
                "network_override": {"mode": "inherit_and_custom", "allowed_fqdns": ["example.com"]},
            },
            "maintenance_command": {"command": "existing maintenance"},
            "org_environment": {"INHERITED": "private default"},
        }

    def run_installer(self, *arguments, responses=None):
        with patch.object(installer, "request", side_effect=responses or [self.current]) as request:
            with contextlib.redirect_stdout(io.StringIO()) as output:
                result = installer.main(["--domain", "app.datadoghq.com", "--authenticated", *arguments])
        return result, request, output.getvalue()

    def test_preview_never_writes_or_discloses_settings(self):
        result, request, output = self.run_installer()
        self.assertEqual(result, 0)
        self.assertEqual(request.call_args_list[0].args, ("app.datadoghq.com",))
        self.assertEqual(request.call_count, 1)
        self.assertNotIn("private value", output)
        self.assertNotIn("private default", output)
        self.assertNotIn("TOKEN", output)

    def test_payload_preserves_setup_settings_without_org_defaults(self):
        original = copy.deepcopy(self.current)
        payload = installer.proposed_config(self.current)
        setup = payload["setup_command"]
        self.assertEqual(
            {k: v for k, v in setup.items() if k != "command"},
            {k: v for k, v in original["setup_command"].items() if k != "command"},
        )
        self.assertNotIn("org_environment", payload)
        self.assertNotIn("snapshot_enabled", payload)
        self.assertNotIn("secrets", payload)
        self.assertEqual(self.current, original)

    def test_absent_update_file_preserves_maintenance(self):
        with patch.object(Path, "is_file", return_value=False):
            self.assertNotIn("maintenance_command", installer.proposed_config(self.current))

    def test_present_update_file_installs_maintenance(self):
        with patch.object(Path, "is_file", return_value=True):
            payload = installer.proposed_config(self.current)
        self.assertEqual(payload["maintenance_command"]["command"], "bash " + installer.SCRIPT_PATH + "/update.sh")

    def test_apply_backs_up_exact_settings_before_post(self):
        desired = installer.proposed_config(self.current)
        saved = {**self.current, **desired}
        with tempfile.TemporaryDirectory() as directory:
            backup = Path(directory) / "config.json"
            _, request, _ = self.run_installer(
                "--apply", "--backup", str(backup), responses=[self.current, self.current, saved]
            )
            self.assertEqual(request.call_args_list[-1].args[1], desired)
            self.assertEqual(json.loads(backup.read_text()), self.current)
            self.assertEqual(backup.stat().st_mode & 0o777, 0o600)

    def test_concurrent_change_aborts_without_post(self):
        with tempfile.TemporaryDirectory() as directory:
            backup = Path(directory) / "config.json"
            with self.assertRaisesRegex(ValueError, "changed"):
                self.run_installer(
                    "--apply", "--backup", str(backup), responses=[self.current, {**self.current, "updated_at": "new"}]
                )
            self.assertTrue(backup.is_file())

    def test_existing_backup_is_never_overwritten(self):
        with tempfile.TemporaryDirectory() as directory:
            backup = Path(directory) / "config.json"
            backup.write_text("keep")
            with self.assertRaises(FileExistsError):
                self.run_installer("--apply", "--backup", str(backup))
            self.assertEqual(backup.read_text(), "keep")

    def test_repeated_install_is_read_only(self):
        configured = {**self.current, **installer.proposed_config(self.current)}
        _, request, output = self.run_installer(responses=[configured])
        self.assertEqual(request.call_count, 1)
        self.assertIn("already installed", output)

    def test_wrong_repository_is_rejected(self):
        with self.assertRaises(ValueError):
            installer.proposed_config({**self.current, "repo_id": "github.com/other/repo"})

    def test_noncustom_mode_is_rejected(self):
        self.current["setup_command"]["mode"] = "generated"
        with self.assertRaises(ValueError):
            installer.proposed_config(self.current)

    def test_apply_requires_backup(self):
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.run_installer("--apply")

    def test_backup_cannot_be_inside_checkout(self):
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.run_installer("--apply", "--backup", str(installer.SCRIPT_DIR / "backup.json"))

    def test_foreign_domain_is_rejected(self):
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            installer.main(["--domain", "example.com", "--authenticated"])

    def test_authenticated_redirect_is_refused(self):
        handler = installer.NoRedirect()
        self.assertIsNone(handler.redirect_request(None, None, 302, "", {}, "https://example.com"))

    def test_unconfirmed_save_retains_backup(self):
        with tempfile.TemporaryDirectory() as directory:
            backup = Path(directory) / "config.json"
            with self.assertRaisesRegex(ValueError, "did not confirm"):
                self.run_installer(
                    "--apply", "--backup", str(backup), responses=[self.current, self.current, self.current]
                )
            self.assertEqual(json.loads(backup.read_text()), self.current)

    def test_authentication_uses_dd_auth_for_requested_organization(self):
        with patch.object(installer.subprocess, "call", return_value=0) as call:
            installer.main(["--domain", "app.datadoghq.eu"])
        self.assertEqual(call.call_args.args[0][:4], ["dd-auth", "--domain", "app.datadoghq.eu", "--"])


if __name__ == "__main__":
    unittest.main()
