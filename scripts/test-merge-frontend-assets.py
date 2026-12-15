#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
import importlib.util
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("merge_assets", Path(__file__).with_name("merge-frontend-assets.py"))
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class FrontendReleaseTests(unittest.TestCase):
    def test_old_shell_assets_survive_without_replacing_new_shell(self):
        with tempfile.TemporaryDirectory() as temp:
            old, new = Path(temp) / "old", Path(temp) / "new"
            for directory in (old, new):
                (directory / "assets").mkdir(parents=True)
            (old / "index.html").write_text('<script src="/assets/index-OLD123.js"></script>')
            (old / "assets/index-OLD123.js").write_bytes(b"previous bytes")
            (old / "assets/config.json").write_text("not an immutable console asset")
            (new / "index.html").write_text('<script src="/assets/index-NEW456.js"></script>')
            (new / "assets/index-NEW456.js").write_bytes(b"current bytes")
            module.preserve_assets(old, new)
            self.assertEqual((new / "assets/index-OLD123.js").read_bytes(), b"previous bytes")
            self.assertEqual((new / "assets/index-NEW456.js").read_bytes(), b"current bytes")
            self.assertIn("NEW456", (new / "index.html").read_text())
            self.assertFalse((new / "assets/config.json").exists())

    def test_hash_collision_fails_instead_of_overwriting_bytes(self):
        with tempfile.TemporaryDirectory() as temp:
            old, new = Path(temp) / "old", Path(temp) / "new"
            for directory in (old, new):
                (directory / "assets").mkdir(parents=True)
                (directory / "index.html").write_text("shell")
                (directory / "assets/index-SAME12.js").write_text(directory.name)
            with self.assertRaisesRegex(ValueError, "different content"):
                module.preserve_assets(old, new)


if __name__ == "__main__":
    unittest.main()
