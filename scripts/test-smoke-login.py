#!/usr/bin/env python3
"""Check browser-login shell arguments with Bash, including macOS Bash 3.2.

Set SMOKE_TEST_BASH to test with a specific Bash executable.
"""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]


class SmokeLoginTest(unittest.TestCase):
    def test_browser_login_preserves_credentials_and_checks_the_response(self):
        source = (ROOT / "scripts/smoke-test.sh").read_text()
        login = source[source.index("COOKIE_JAR="):source.index("COOKIE_HEADER=")]
        for status, body, curl_exit, expected in (
            ("204", "", "0", 0),
            ("401", "", "0", 1),
            ("204", "unexpected body", "0", 1),
            ("000", "", "7", 1),
        ):
            with self.subTest(status=status, body=body, curl_exit=curl_exit):
                with tempfile.TemporaryDirectory(prefix="brolly smoke ") as workdir:
                    result = subprocess.run(
                        [os.environ.get("SMOKE_TEST_BASH", "bash"), "-c", '''
set -euo pipefail
ADMIN=https://example.invalid
SMOKE_PASSWORD=MOCK_PASSWORD
curl() {
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --data) printf '%s' "$2" > "$WORKDIR/request"; shift ;;
      -o) printf '%s' "$RESPONSE_BODY" > "$2"; shift ;;
    esac
    shift
  done
  printf '%s' "$RESPONSE_STATUS"
  return "$CURL_EXIT"
}
fail() { printf '%s\\n' "$1" >&2; exit 1; }
''' + login],
                        env={**os.environ, "WORKDIR": workdir, "RESPONSE_STATUS": status,
                             "RESPONSE_BODY": body, "CURL_EXIT": curl_exit},
                        text=True, capture_output=True, check=False,
                    )
                    self.assertEqual(result.returncode, expected, result.stderr)
                    self.assertNotIn("too many arguments", result.stderr)
                    self.assertEqual(
                        (Path(workdir) / "request").read_text(),
                        '{"username":"admin","password":"MOCK_PASSWORD"}',
                    )


if __name__ == "__main__":
    unittest.main()
