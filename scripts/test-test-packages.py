"""Exercise the package runner without compiling Go packages."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


RUNNER = Path(__file__).resolve().parents[1] / ".github/scripts/test-packages.sh"


class PackageRunnerTests(unittest.TestCase):
    def test_packages_coverage_and_failures(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            go = root / "go"
            go.write_text("""#!/usr/bin/env bash
set -eu
if [[ $1 == tool ]]; then
  printf '%s\\n' "$FAKE_GINKGO"
elif [[ ${FAIL_LIST:-0} == 1 ]]; then
  exit 9
else
  printf '%s\\n' /fixture/first /fixture/e2e /fixture/node_modules/dep '/fixture/second package'
fi
""")
            ginkgo = root / "ginkgo"
            ginkgo.write_text("""#!/usr/bin/env bash
set -eu
out=''
for arg in "$@"; do
  case "$arg" in --output-dir=*) out=${arg#*=};; esac
done
package=${!#}
printf '%s\\n' "$package" >> "$CALLS"
if [[ ${FAIL_PACKAGE:-0} == 1 && $package == /fixture/first ]]; then exit 1; fi
printf '%s\\n' '[]' > "$out/specs.json"
printf 'mode: atomic\\n%s/file.go:1.1,2.1 1 1\\n' "$package" > "$out/coverage.txt"
""")
            go.chmod(0o755)
            ginkgo.chmod(0o755)
            env = os.environ | {
                "PATH": f"{root}:{os.environ['PATH']}",
                "FAKE_GINKGO": str(ginkgo),
                "CALLS": str(root / "calls"),
            }
            for name, overrides, success in [
                ("coverage", {}, True),
                ("failed package", {"FAIL_PACKAGE": "1"}, False),
                ("failed discovery", {"FAIL_LIST": "1"}, False),
            ]:
                with self.subTest(name=name):
                    (root / "calls").write_text("")
                    result = subprocess.run(
                        ["bash", str(RUNNER), "--cover", "--coverprofile=coverage.txt"],
                        cwd=root, env=env | overrides, capture_output=True, text=True,
                        check=False,
                    )
                    self.assertEqual(result.returncode == 0, success, result.stderr)
                    if success:
                        self.assertCountEqual(
                            (root / "calls").read_text().splitlines(),
                            ["/fixture/first", "/fixture/second package"],
                        )
                        self.assertEqual(
                            (root / "coverage.txt").read_text().count("mode: atomic"), 1,
                        )
                        self.assertEqual(len((root / "coverage.txt").read_text().splitlines()), 3)


if __name__ == "__main__":
    unittest.main()
