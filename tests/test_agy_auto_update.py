import contextlib
import importlib.util
import io
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("agy_auto_update", Path(__file__).resolve().parents[1] / "deploy/agy-auto-update.py")
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)


class AutoUpdateTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.release = self.root / "managed/releases"
        self.release.mkdir(parents=True)
        self.current = self.root / "managed/current"
        self.staged = self.root / "managed/staged"
        self.source = self.root / "agy"
        self.source.write_text("#!/bin/sh\necho 1.5.13\n")
        self.source.chmod(0o700)
        for name, value in {"ROOT": self.root / "managed", "RELEASES": self.release,
                            "CURRENT": self.current, "STAGED": self.staged, "SOURCE": self.source,
                            "STATE": self.root / "state"}.items():
            p = patch.object(mod, name, value)
            p.start()
            self.addCleanup(p.stop)

    def test_stage_is_immutable_and_content_addressed(self):
        candidate, found = mod.stage()
        self.assertEqual(found, "1.5.13")
        self.assertEqual(len(candidate.name), 64)
        self.assertEqual((candidate / "agy").stat().st_mode & 0o777, 0o555)
        self.assertEqual(candidate.stat().st_mode & 0o777, 0o555)
        self.assertEqual(mod.stage()[0], candidate)

    def test_activate_rolls_back_after_failed_worker_restart(self):
        new, _ = mod.stage()
        old = self.root / "old"
        old.mkdir()
        (old / "agy").write_text("#!/bin/sh\necho 1.5.4\n")
        (old / "agy").chmod(0o700)
        mod.set_release_link(self.current, old)
        with (
            patch.object(mod, "unit_pid", return_value=0),
            patch.object(mod, "restart_worker", side_effect=[RuntimeError("bad candidate"), None]) as restart,
        ):
            with self.assertRaisesRegex(RuntimeError, "bad candidate"):
                mod.activate(new)
        self.assertEqual(mod.current_target(), old)
        self.assertEqual([x.args[0] for x in restart.call_args_list], [new, old])

    def test_switch_recovers_incomplete_previous_cutover(self):
        candidate, _ = mod.stage()
        mod.set_release_link(self.current, candidate)
        with patch.object(mod, "healthy", return_value=False), patch.object(mod, "cutover") as restart:
            with contextlib.redirect_stdout(io.StringIO()):
                mod.switch(candidate)
        restart.assert_called_once_with(candidate)

    def test_timer_stages_without_invoking_cutover(self):
        candidate, _ = mod.stage()
        old = self.root / "old"
        old.mkdir()
        mod.set_release_link(self.current, old)
        with (
            patch.object(mod, "run", wraps=mod.run) as run,
            patch.object(mod, "cutover") as cutover,
            contextlib.redirect_stdout(io.StringIO()) as out,
        ):
            mod.update()
        self.assertIn("staged for explicit apply", out.getvalue())
        self.assertEqual(mod.current_target(), old)
        self.assertEqual(self.staged.resolve(), candidate)
        self.assertNotIn(str(mod.SYSTEMCTL), [str(call.args[0][0]) for call in run.call_args_list])
        cutover.assert_not_called()

    def test_busy_apply_preserves_staged_update(self):
        candidate, _ = mod.stage()
        mod.set_release_link(self.staged, candidate)
        with patch.object(mod, "cutover", side_effect=RuntimeError("MCP job active")):
            with self.assertRaisesRegex(RuntimeError, "MCP job active"):
                mod.apply()
        self.assertEqual(self.staged.resolve(), candidate)

    def test_successful_apply_consumes_staged_update(self):
        candidate, _ = mod.stage()
        mod.set_release_link(self.staged, candidate)
        with (
            patch.object(mod, "cutover", side_effect=lambda path: mod.set_release_link(self.current, path)) as cutover,
            contextlib.redirect_stdout(io.StringIO()),
        ):
            mod.apply()
        cutover.assert_called_once_with(candidate)
        self.assertEqual(mod.current_target(), candidate)
        self.assertFalse(self.staged.is_symlink())

    def test_unmanaged_target_is_rejected(self):
        with self.assertRaisesRegex(RuntimeError, "invalid staged"):
            mod.switch(self.root)

    def test_refuses_downgrade(self):
        candidate, _ = mod.stage()
        old = self.root / "old"
        old.mkdir()
        (old / "agy").write_text("#!/bin/sh\necho 1.6.0\n")
        (old / "agy").chmod(0o700)
        mod.set_release_link(self.current, old)
        with self.assertRaisesRegex(RuntimeError, "older version"):
            mod.switch(candidate)
        self.assertEqual(mod.current_target(), old)


if __name__ == "__main__":
    unittest.main()
