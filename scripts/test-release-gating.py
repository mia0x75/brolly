#!/usr/bin/env python3
"""Check that release channels only receive the tested candidate digest.

Install dependencies with: python3 -m pip install -r scripts/requirements-test.txt
Run from the repository root with: make test-release-gating
"""

from fnmatch import fnmatchcase
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[1]


class ReleaseGatingTest(unittest.TestCase):
    def setUp(self):
        self.jobs = yaml.safe_load(
            (ROOT / ".github/workflows/release.yml").read_text()
        )["jobs"]

    def test_candidate_does_not_publish_release_tags(self):
        job = self.jobs["docker"]
        builds = [
            step for step in job["steps"]
            if step.get("uses", "").startswith("docker/build-push-action@")
        ]
        self.assertEqual(len(builds), 1)
        build = builds[0]
        self.assertTrue(build["with"]["push"])
        self.assertEqual(
            build["with"]["platforms"], "linux/amd64,linux/arm/v7,linux/arm64"
        )
        self.assertEqual(
            build["with"]["tags"],
            "ghcr.io/mia0x75/brolly:candidate-${{ github.run_id }}-${{ github.run_attempt }}",
        )
        self.assertEqual(
            job["outputs"]["image"],
            "ghcr.io/mia0x75/brolly@${{ steps.build.outputs.digest }}",
        )
        self.assertEqual(build["id"], "build")
        self.assertEqual(job["outputs"]["tags"], "${{ steps.docker_meta.outputs.tags }}")
        meta = next(step for step in job["steps"] if step.get("id") == "docker_meta")
        self.assertEqual(meta["with"]["flavor"], "latest=false")

    def test_every_failed_check_blocks_promotion(self):
        finalize = self.jobs["finalize"]
        self.assertNotIn("if", finalize)
        self.assertTrue(
            {"build", "darwin", "test", "test-macos", "docker", "test-docker"}
            .issubset(finalize["needs"])
        )
        smoke = self.jobs["test-docker"]
        self.assertEqual(smoke["needs"], "docker")
        self.assertEqual(smoke["env"]["IMAGE"], "${{ needs.docker.outputs.image }}")
        self.assertEqual(
            set(smoke["strategy"]["matrix"]["platform"]),
            {"linux/amd64", "linux/arm/v7", "linux/arm64"},
        )
        runs = [s["run"] for s in smoke["steps"] if "run" in s]
        self.assertTrue(
            any('scripts/smoke-test.sh --image "$IMAGE"' in run for run in runs)
        )
        promotion = next(
            step for step in finalize["steps"]
            if step.get("name") == "Promote tested Docker image"
        )
        self.assertNotIn("if", promotion)
        self.assertEqual(promotion["env"]["IMAGE"], "${{ needs.docker.outputs.image }}")
        self.assertEqual(promotion["env"]["TAGS"], "${{ needs.docker.outputs.tags }}")
        self.assertIn(
            'docker buildx imagetools create "${TAG_ARGS[@]}" "$IMAGE"',
            promotion["run"],
        )
        self.assertFalse(any(
            step.get("uses", "").startswith("docker/build-push-action@")
            for step in finalize["steps"]
        ))
        publication = next(
            step for step in finalize["steps"]
            if "gh release edit" in step.get("run", "")
        )
        self.assertLess(
            finalize["steps"].index(promotion), finalize["steps"].index(publication)
        )

    def test_latest_uses_the_highest_published_stable_release(self):
        latest = self.jobs.get("latest", {})
        self.assertEqual(latest.get("needs"), "finalize")
        self.assertFalse(latest.get("concurrency", {}).get("cancel-in-progress", True))
        step = next(s for s in latest["steps"] if s.get("name") == "Promote latest stable image")
        releases = [
            {"tag_name": "v2.9.0", "draft": False, "prerelease": False},
            {"tag_name": "v2.10.0", "draft": False, "prerelease": False},
            {"tag_name": "v3.0.0-rc.1", "draft": False, "prerelease": True},
            {"tag_name": "v4.0.0", "draft": True, "prerelease": False},
            {"tag_name": "v8.0.0-preview", "draft": False, "prerelease": False},
            {"tag_name": "v02.11.0", "draft": False, "prerelease": False},
        ]
        for trigger in ("v2.9.0", "v3.0.0-rc.1", "v2.10.0"):
            with self.subTest(trigger=trigger):
                result = self.run_latest(step, [releases[:1], releases[1:]], trigger)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(
                    result.stdout.strip(),
                    "buildx imagetools create --tag ghcr.io/example/brolly:latest ghcr.io/example/brolly:v2.10.0",
                )

    def test_latest_has_no_write_without_a_published_stable_release(self):
        latest = self.jobs.get("latest", {})
        self.assertEqual(latest.get("needs"), "finalize")
        step = next(s for s in latest["steps"] if s.get("name") == "Promote latest stable image")
        for pages in ([], [[{"tag_name": "v3.0.0-rc.1", "draft": False, "prerelease": True}]]):
            with self.subTest(pages=pages):
                result = self.run_latest(step, pages, "v3.0.0-rc.1")
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, "")

    def test_release_lookup_failure_does_not_write_latest(self):
        latest = self.jobs["latest"]
        step = next(s for s in latest["steps"] if s.get("name") == "Promote latest stable image")
        result = self.run_latest(step, [], "v2.10.0", lookup_fails=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")

    @staticmethod
    def run_latest(step, pages, trigger, lookup_fails=False):
        return subprocess.run(
            ["bash", "-c", '''
gh() {
    if [ "$MOCK_LOOKUP_FAILS" = 1 ]; then return 1; fi
    printf '%s' "$MOCK_RELEASES"
}
docker() { printf '%s\\n' "$*"; }
''' + step["run"]],
            env={
                **os.environ,
                "MOCK_RELEASES": json.dumps(pages),
                "MOCK_LOOKUP_FAILS": "1" if lookup_fails else "0",
                "GITHUB_REF_NAME": trigger,
                "GITHUB_REPOSITORY": "example/brolly",
                "IMAGE_REPOSITORY": "ghcr.io/example/brolly",
            },
            text=True,
            capture_output=True,
            check=False,
        )


class DevelopmentDockerTagTest(unittest.TestCase):
    def setUp(self):
        self.workflow = yaml.load(
            (ROOT / ".github/workflows/development-docker.yml").read_text(),
            Loader=yaml.BaseLoader,
        )
        self.step = next(
            step for step in self.workflow["jobs"]["docker"]["steps"]
            if step.get("id") == "get_vars"
        )

    def run_vars(self, branch):
        ref = subprocess.run(
            ["git", "check-ref-format", "--branch", branch],
            capture_output=True, text=True, check=False,
        )
        self.assertEqual(ref.returncode, 0, ref.stderr)
        self.assertNotIn("/", branch)
        self.assertTrue(any(
            fnmatchcase(branch, pattern)
            for pattern in self.workflow["on"]["push"]["branches"]
        ))
        with tempfile.TemporaryDirectory() as workdir:
            output = Path(workdir) / "outputs"
            result = subprocess.run(
                ["bash", "-euo", "pipefail", "-c", '''
git() { printf '%s\\n' v0.0.0; }
''' + self.step["run"].replace("${{ github.repository }}", "example/brolly")],
                cwd=workdir,
                env={**os.environ, "GITHUB_REF": "refs/heads/" + branch,
                     "GITHUB_OUTPUT": str(output)},
                capture_output=True, text=True, check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertFalse((Path(workdir) / "injected").exists())
            return dict(line.split("=", 1) for line in output.read_text().splitlines())

    def test_feature_branches_produce_valid_distinct_bounded_tags(self):
        branches = (
            "fb-fix+cache", "fb-fix-cache",
            "fb-" + "a" * 200 + "+cache",
            "fb-" + "a" * 200 + "-cache",
            "fb-$(touch${IFS}injected)",
        )
        tags = set()
        for branch in branches:
            with self.subTest(branch=branch):
                values = self.run_vars(branch)
                self.assertEqual(values["branch"], branch)
                image = values["tags"]
                self.assertTrue(image.startswith("ghcr.io/example/brolly:"))
                tag = image.removeprefix("ghcr.io/example/brolly:")
                self.assertRegex(tag, r"\A[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}\Z")
                self.assertNotIn(tag, tags)
                tags.add(tag)
                self.assertEqual(self.run_vars(branch)["tags"], image)

    def test_main_keeps_its_existing_channel_tags(self):
        self.assertEqual(
            self.run_vars("main")["tags"],
            "ghcr.io/example/brolly:main , ghcr.io/example/brolly:development",
        )


class MakefileGatingTest(unittest.TestCase):
    def test_embedded_input_changes_trigger_push_checks(self):
        workflow = yaml.load(
            (ROOT / ".github/workflows/makefile.yml").read_text(),
            Loader=yaml.BaseLoader,
        )
        events = workflow["on"]
        self.assertIn("pull_request", events)
        paths = events["push"]["paths"]
        self.assertIn(".github/workflows/development-docker.yml", paths)
        for path in (
            "web/index.html",
            "web/robots.txt",
            "web/static/rapidoc.html",
            "web/static/assets/example.js",
            "web/dashboard/assets/example.js",
            "docs/api/openapi.yaml",
            "docs/config.schema.json",
        ):
            with self.subTest(path=path):
                self.assertTrue(any(fnmatchcase(path, pattern) for pattern in paths))
        self.assertFalse(
            any(fnmatchcase("docs/configuration.md", pattern) for pattern in paths)
        )


class SmokeProcessTest(unittest.TestCase):
    def run_function(self, name, owned_alive=False, winpid="4242", platform="windows"):
        source = (ROOT / "scripts/smoke-test.sh").read_text()
        match = re.search(r"(?ms)^" + name + r"\(\) \{.*?^\}", source)
        self.assertIsNotNone(match)
        helper = re.search(r"(?ms)^windows_server_pid\(\) \{.*?^\}", source)
        with tempfile.TemporaryDirectory() as workdir:
            owned = Path(workdir) / "owned"
            owned.mkdir()
            calls = Path(workdir) / "calls"
            kills = Path(workdir) / "kills"
            result = subprocess.run(
                ["bash", "-c", '''
set -euo pipefail
IMAGE=
SERVER_PID=42
SERVER_WINPID=
BIN_NAME=brolly.exe
CONTAINER_NAME=unused
cat() {
  [ "$*" = /proc/42/winpid ] || return 1
  printf '%s' "$WINPID"
}
kill() { printf '%s\\n' "$*" > "$KILLS_FILE"; }
taskkill() { printf '%s\\n' "$*" > "$CALLS_FILE"; }
tasklist() {
  if [[ "$*" == *'PID eq 4242'* ]]; then
    if [ "$OWNED_ALIVE" = 1 ]; then
      printf '"brolly.exe","4242","Console","1","1 K"\\n'
    else
      printf 'INFO: No tasks are running which match the specified criteria.\\n'
    fi
  else
    printf '"brolly.exe","9999","Console","1","1 K"\\n'
  fi
}
''' + (helper[0] + "\n" if helper else "") + match[0] + "\n" + name],
                env={
                    **os.environ, "WORKDIR": str(owned), "CALLS_FILE": str(calls),
                    "KILLS_FILE": str(kills), "OWNED_ALIVE": "1" if owned_alive else "0",
                    "WINPID": winpid, "OS": platform,
                },
                text=True, capture_output=True, check=False,
            )
            return (
                result,
                calls.read_text().strip() if calls.exists() else "",
                kills.read_text().strip() if kills.exists() else "",
            )

    def test_cleanup_targets_only_the_owned_windows_pid(self):
        result, calls, kills = self.run_function("cleanup")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, "//PID 4242 //T //F")
        self.assertEqual(kills, "")

    def test_same_name_process_does_not_keep_the_owned_instance_alive(self):
        result, _, _ = self.run_function("server_running")
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        result, _, _ = self.run_function("server_running", owned_alive=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_invalid_mapping_never_calls_taskkill(self):
        for winpid in ("", "0", "-1", "4242 9999", "brolly.exe"):
            with self.subTest(winpid=winpid):
                result, calls, kills = self.run_function("cleanup", winpid=winpid)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(calls, "")
                self.assertEqual(kills, "42")
                result, _, _ = self.run_function("server_running", winpid=winpid)
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)

    def test_unix_cleanup_retains_the_owned_pid(self):
        result, calls, kills = self.run_function("cleanup", platform="unix")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, "")
        self.assertEqual(kills, "42")


if __name__ == "__main__":
    unittest.main()
