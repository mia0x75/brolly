#!/usr/bin/env python3
"""Use a fake remover so regressions cannot delete real filesystem contents."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class MakeCleanTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.record = self.root / "calls.json"
        fake_bin = self.root / "tools"
        fake_bin.mkdir()
        fake_rm = fake_bin / "rm"
        fake_rm.write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, sys\n"
            "from pathlib import Path\n"
            'Path(os.environ["CLEAN_CALL_PATH"]).write_text('
            'json.dumps({"cwd": os.getcwd(), "args": sys.argv[1:]}))\n'
        )
        fake_rm.chmod(0o700)
        self.env = dict(os.environ, CLEAN_CALL_PATH=str(self.record),
                        PATH=str(fake_bin) + os.pathsep + os.environ["PATH"])

    def clean(self, output):
        makefile = Path(__file__).resolve().parents[1] / "Makefile"
        return subprocess.run(
            ["make", "--no-print-directory", "VERSION=test", "-f", str(makefile),
             "clean", "BIN_OUT_DIR=" + output.replace("$", "$$")],
            cwd=self.root, env=self.env, capture_output=True, text=True, check=False,
        )

    def test_rejects_empty_and_root_paths(self):
        link = self.root / "root-link"
        link.symlink_to("/", target_is_directory=True)
        for output in ["", "/", "//", "/tmp/..", str(link)]:
            with self.subTest(output=output):
                self.record.unlink(missing_ok=True)
                result = self.clean(output)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertFalse(self.record.exists(), "unsafe path reached rm")

    def test_missing_output_is_a_noop(self):
        shadow = self.root / "server"
        shadow.mkdir()
        (shadow / "source.go").write_text("fixture")
        for name in ["missing", 's"erver"']:
            with self.subTest(name=name):
                self.record.unlink(missing_ok=True)
                result = self.clean(str(self.root / name))
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertFalse(self.record.exists(), "missing path reached rm")

    def test_shell_characters_keep_the_deletion_inside_output(self):
        for name in ["build output", 'build"output"', "build'output",
                     "build`printf output`", "build$(printf output)", "build;output"]:
            with self.subTest(name=name):
                self.record.unlink(missing_ok=True)
                output = self.root / name
                output.mkdir()
                target = output / "compiled binary"
                target.write_text("fixture")
                result = self.clean(str(output))
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertTrue(self.record.exists(), "literal output path did not reach rm")
                call = json.loads(self.record.read_text())
                cwd = Path(call["cwd"])
                paths = [value for value in call["args"] if not value.startswith("-")]
                self.assertEqual(cwd, output)
                self.assertEqual([(cwd / value).resolve() for value in paths], [target])


if __name__ == "__main__":
    unittest.main()
