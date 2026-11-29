#!/usr/bin/env python3
"""Check that release channels only receive the tested candidate digest."""

from pathlib import Path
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
            "ghcr.io/mia0x75/denyzer:candidate-${{ github.run_id }}-${{ github.run_attempt }}",
        )
        self.assertEqual(
            job["outputs"]["image"],
            "ghcr.io/mia0x75/denyzer@${{ steps.build.outputs.digest }}",
        )
        self.assertEqual(build["id"], "build")
        self.assertEqual(job["outputs"]["tags"], "${{ steps.docker_meta.outputs.tags }}")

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


if __name__ == "__main__":
    unittest.main()
