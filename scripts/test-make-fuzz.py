#!/usr/bin/env python3
"""Check that make fuzz propagates discovery failures and accepts empty packages."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class MakeFuzzTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        fixture = Path(self.temporary.name)
        tools = fixture / "tools"
        tools.mkdir()
        fake_go = tools / "go"
        fake_go.write_text(
            "#!/usr/bin/env python3\n"
            "import os, sys\n"
            "args = sys.argv[1:]\n"
            "if args[:1] == ['env']:\n"
            "    values = {'GOPATH': os.environ['FAKE_GOPATH'], 'GOARCH': 'amd64', 'GOARM': ''}\n"
            "    print(values[args[-1]])\n"
            "elif args[:2] == ['test', '-list']:\n"
            "    if os.environ['FAKE_GO_MODE'] == 'discovery-error':\n"
            "        print('package discovery failed', file=sys.stderr)\n"
            "        raise SystemExit(1)\n"
            "    print('TestWithoutFuzzTargets')\n"
            "elif '-fuzz' in args:\n"
            "    print('unexpected fuzz execution', file=sys.stderr)\n"
            "    raise SystemExit(2)\n"
            "else:\n"
            "    print('unexpected go invocation: ' + repr(args), file=sys.stderr)\n"
            "    raise SystemExit(3)\n"
        )
        fake_go.chmod(0o700)
        self.repo = Path(__file__).resolve().parents[1]
        self.env = dict(
            os.environ,
            FAKE_GOPATH=str(fixture / "gopath"),
            PATH=str(tools) + os.pathsep + os.environ["PATH"],
        )

    def run_fuzz(self, mode):
        env = dict(self.env, FAKE_GO_MODE=mode)
        return subprocess.run(
            ["make", "--no-print-directory", "fuzz", "FUZZ_PKGS=./config", "FUZZ_TIME=1s"],
            cwd=self.repo,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )

    def test_fails_when_fuzz_target_discovery_fails(self):
        result = self.run_fuzz("discovery-error")
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("package discovery failed", result.stderr)

    def test_succeeds_when_package_has_no_fuzz_targets(self):
        result = self.run_fuzz("empty")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
