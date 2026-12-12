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
        fixture = Path(self.temporary.name)
        self.root = fixture / "checkout"
        self.root.mkdir()
        self.record = fixture / "calls.json"
        fake_bin = fixture / "tools"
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
             "PATH=" + self.env["PATH"].replace("$", "$$"),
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

    def test_rejects_checkout_and_ancestor_paths(self):
        link = self.root / "checkout-link"
        link.symlink_to(self.root, target_is_directory=True)
        child = self.root / "bin"
        child.mkdir()
        for output in [".", "..", str(self.root), str(self.root.parent),
                       "bin/..", str(link), str(link / "..")]:
            with self.subTest(output=output):
                self.record.unlink(missing_ok=True)
                result = self.clean(output)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertFalse(self.record.exists(), "source path reached rm")

    def test_allows_a_sibling_with_the_checkout_prefix(self):
        output = self.root.with_name(self.root.name + "-build")
        output.mkdir()
        (output / "binary").write_text("fixture")
        result = self.clean(str(output))
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(json.loads(self.record.read_text())["cwd"], str(output))

    def test_rejects_ancestors_whose_names_end_in_newlines(self):
        fixture = Path(self.temporary.name)
        for suffix in ["\n", "\n\n"]:
            with self.subTest(suffix=suffix):
                self.root = fixture / ("parent" + suffix) / "checkout"
                self.root.mkdir(parents=True)
                self.record.unlink(missing_ok=True)
                result = self.clean("..")
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertFalse(self.record.exists(), "newline ancestor reached rm")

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
                     "build`printf output`", "build$(printf output)", "build;output",
                     "build\noutput", "build output\n", "build\n\n"]:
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
                self.assertTrue(target.is_file(), "fake remover was bypassed")


if __name__ == "__main__":
    unittest.main()
