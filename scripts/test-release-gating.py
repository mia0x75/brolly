#!/usr/bin/env python3
"""Check that release channels only receive the tested candidate digest.

Install dependencies with: python3 -m pip install -r scripts/requirements-test.txt
Run from the repository root with: make test-release-gating
"""

import json
import os
from pathlib import Path
import subprocess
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


if __name__ == "__main__":
    unittest.main()
