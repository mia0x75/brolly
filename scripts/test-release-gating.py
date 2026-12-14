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


class WorkflowSecurityTest(unittest.TestCase):
    def setUp(self):
        self.workflows = {
            path.name: yaml.load(path.read_text(), Loader=yaml.BaseLoader)
            for path in (ROOT / ".github/workflows").glob("*.y*ml")
        }

    def test_checkouts_do_not_persist_credentials(self):
        for name, workflow in self.workflows.items():
            for job in workflow["jobs"].values():
                for step in job.get("steps", []):
                    if step.get("uses", "").startswith("actions/checkout@"):
                        with self.subTest(workflow=name):
                            self.assertEqual(step.get("with", {}).get("persist-credentials"), "false")

    def test_effective_permissions(self):
        expected = {
            "build-bin.yml": {"build": {"contents": "read"}},
            "pr-title.yml": {"pr-title": {"pull-requests": "read"}},
            "makefile.yml": {"make": {"contents": "read"}},
            "development-docker.yml": {
                "check": {},
                "docker": {"contents": "read", "packages": "write"},
                "repo-scan": {"contents": "read", "actions": "read", "security-events": "write"},
                "image-scan": {"contents": "read", "actions": "read", "security-events": "write", "packages": "read"},
                "image-test": {"packages": "read"},
            },
        }
        for name, jobs in expected.items():
            workflow = self.workflows[name]
            for name_job, scopes in jobs.items():
                with self.subTest(workflow=name, job=name_job):
                    self.assertEqual(workflow["jobs"][name_job].get("permissions", workflow.get("permissions")), scopes)

    def test_existing_privilege_boundaries(self):
        expected = {
            "release.yml": {"contents": "read"},
            "docs.yml": {"contents": "read", "pages": "write", "id-token": "write"},
            "codeql-analysis.yml": {"contents": "read", "actions": "read", "security-events": "write"},
            "close_stale.yml": {"issues": "write", "pull-requests": "write"},
            "dependabot-auto-merge.yml": {"contents": "write", "pull-requests": "write"},
        }
        for name, scopes in expected.items():
            workflow = self.workflows[name]
            for name_job, job in workflow["jobs"].items():
                want = scopes
                if name == "release.yml" and name_job in {"build", "finalize"}:
                    want = {"contents": "write"}
                with self.subTest(workflow=name, job=name_job):
                    self.assertEqual(job.get("permissions", workflow.get("permissions")), want)

    def test_dependabot_merge_races(self):
        job = self.workflows["dependabot-auto-merge.yml"]["jobs"]["auto-merge"]
        script = "\n".join(step["run"] for step in job["steps"])
        # Replay GitHub state changes without touching a live pull request.
        fixture = r'''
        sleep() { :; }
        gh() {
          if [[ $1 == api ]]; then echo "review $*" >> calls; return; fi
          case "$2" in
            view) head -1 states; sed -i '1d' states ;;
            merge) echo "merge $*" >> calls; [[ $(grep -c '^merge ' calls) -gt $FAILURES ]] ;;
            *) return 2 ;;
          esac
        }
        '''
        ready = "OPEN abc base CLEAN"
        for states, failures, success, merges in [
            ([ready], 0, True, 1),
            (["OPEN abc base UNKNOWN", ready, "OPEN abc updated CLEAN"], 1, True, 2),
            ([ready, "MERGED abc updated MERGED"], 1, True, 1),
            (["OPEN newer base CLEAN"], 0, True, 0),
            (["OPEN abc base DIRTY"], 0, False, 0),
            ([ready] * 5, 5, False, 5),
        ]:
            with self.subTest(states=states), tempfile.TemporaryDirectory() as directory:
                path = Path(directory)
                (path / "states").write_text("\n".join(states) + "\n")
                (path / "calls").touch()
                result = subprocess.run(
                    ["bash", "-euc", fixture + script], cwd=path, capture_output=True, text=True,
                    env={
                        "PATH": os.defpath, "PR_URL": "mock", "HEAD_SHA": "abc",
                        "GITHUB_REPOSITORY": "owner/repo", "PR_NUMBER": "1",
                        "FAILURES": str(failures),
                    }, timeout=5,
                )
                self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
                self.assertEqual((path / "states").read_text(), "")
                calls = (path / "calls").read_text().splitlines()
                if merges:
                    self.assertIn("commit_id=abc", calls[0])
                self.assertEqual(len(calls), merges + int(merges > 0))
                for call in calls[1:]:
                    self.assertIn("--match-head-commit abc", call)

    def test_metadata_migration_retains_channel_gate(self):
        job = self.workflows["release.yml"]["jobs"]["docker"]
        meta = next(step for step in job["steps"] if step.get("id") == "docker_meta")
        self.assertEqual(meta["uses"].split("@")[0], "docker/metadata-action")
        self.assertEqual(meta["with"]["flavor"], "latest=false")
        self.assertEqual(job["outputs"]["tags"], "${{ steps.docker_meta.outputs.tags }}")


class ReleaseGatingTest(unittest.TestCase):
    def setUp(self):
        self.jobs = yaml.safe_load(
            (ROOT / ".github/workflows/release.yml").read_text()
        )["jobs"]

    def test_frontend_verification_failure_blocks_prepare(self):
        steps = self.jobs["prepare"]["steps"]
        checks = [step for step in steps if "bun run verify" in step.get("run", "")]
        self.assertEqual(len(checks), 1)
        check = checks[0]
        self.assertEqual(check.get("working-directory"), "frontend")
        self.assertNotIn("if", check)
        self.assertFalse(check.get("continue-on-error", False))
        upload = next(step for step in steps if step.get("name") == "Upload dashboard")
        self.assertLess(steps.index(check), steps.index(upload))
        for job in ("build", "darwin", "docker"):
            self.assertEqual(self.jobs[job]["needs"], "prepare")
        for status in (0, 1):
            with self.subTest(verify_exit=status):
                result = subprocess.run(
                    ["bash", "-e", "-c", '''
bun() {
    if [ "$*" = 'install --frozen-lockfile' ]; then return 0; fi
    if [ "$*" = 'run verify' ]; then return "$MOCK_VERIFY_EXIT"; fi
    return 99
}
''' + check["run"]],
                    env={**os.environ, "MOCK_VERIFY_EXIT": str(status)},
                    capture_output=True, text=True, check=False,
                )
                self.assertEqual(result.returncode, status, result.stdout + result.stderr)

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

    def run_vars(self, branch, ref_prefix="refs/heads/"):
        ref = subprocess.run(
            ["git", "check-ref-format", "--branch", branch],
            capture_output=True, text=True, check=False,
        )
        self.assertEqual(ref.returncode, 0, ref.stderr)
        self.assertNotIn("/", branch)
        with tempfile.TemporaryDirectory() as workdir:
            output = Path(workdir) / "outputs"
            result = subprocess.run(
                ["bash", "-euo", "pipefail", "-c", '''
git() { printf '%s\\n' v0.0.0; }
''' + self.step["run"].replace("${{ github.repository }}", "example/brolly")],
                cwd=workdir,
                env={**os.environ, "GITHUB_REF": ref_prefix + branch,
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

    def test_version_tag_build_does_not_publish_release_or_main_channels(self):
        values = self.run_vars("v0.38.0", ref_prefix="refs/tags/")
        self.assertRegex(
            values["tags"],
            r"\Aghcr.io/example/brolly:refs-tags-v0\.38\.0-[a-f0-9]{12}\Z",
        )


class MakefileGatingTest(unittest.TestCase):
    def test_build_timestamps_with_portable_date(self):
        with tempfile.TemporaryDirectory() as workdir:
            date = Path(workdir) / "date"
            date.write_text(
                "#!/bin/sh\n"
                "case \"$*\" in\n"
                "  '-u +%Y-%m-%dT%H:%M:%SZ') printf '%s\\n' '2026-12-12T04:00:00Z' ;;\n"
                "  *) printf '%s\\n' 'date: unsupported option' >&2; exit 1 ;;\n"
                "esac\n"
            )
            date.chmod(0o755)
            environment = os.environ.copy()
            environment.pop("BUILD_TIME", None)
            environment["PATH"] = str(date.parent) + os.pathsep + environment["PATH"]
            for override, expected in (
                (None, "2026-12-12T04:00:00Z"),
                ("2026-12-12T12:00:00+08:00", "2026-12-12T12:00:00+08:00"),
            ):
                for target, argument in (
                    ("build", "-X github.com/mia0x75/brolly/util.BuildTime="),
                    ("docker-build", "--build-arg BUILD_TIME="),
                ):
                    with self.subTest(build_time=override, target=target):
                        arguments = ["make", "-n", target, "VERSION=mock-version"]
                        if override is not None:
                            arguments.append("BUILD_TIME=" + override)
                        result = subprocess.run(
                            arguments, cwd=ROOT, env=environment,
                            text=True, capture_output=True, check=False,
                        )
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertIn(argument + expected, result.stdout)
                        self.assertEqual(result.stderr, "")

    def test_main_and_version_tags_trigger_push_checks(self):
        for filename in ("makefile.yml", "codeql-analysis.yml", "development-docker.yml"):
            workflow = yaml.load(
                (ROOT / ".github/workflows" / filename).read_text(),
                Loader=yaml.BaseLoader,
            )
            events = workflow["on"]
            if filename != "development-docker.yml":
                self.assertIn("pull_request", events)
            push = events["push"]
            for kind, ref, expected in (
                ("branches", "main", True),
                ("branches", "feature/checks", False),
                ("branches", "fb-checks", False),
                ("branches", "main-preview", False),
                ("tags", "v0.38.0", True),
                ("tags", "v0.39.0-rc.1", True),
                ("tags", "release-0.38.0", False),
            ):
                with self.subTest(workflow=filename, kind=kind, ref=ref):
                    self.assertEqual(
                        any(fnmatchcase(ref, pattern) for pattern in push.get(kind, [])),
                        expected,
                    )
            with self.subTest(workflow=filename):
                for filter_name in ("paths", "paths-ignore", "branches-ignore", "tags-ignore"):
                    self.assertNotIn(filter_name, push)


class ReleaseMetadataTest(unittest.TestCase):
    def test_release_uses_tag_prerelease_detection(self):
        release = yaml.load(
            (ROOT / ".goreleaser.yml").read_text(), Loader=yaml.BaseLoader
        )["release"]
        self.assertEqual(release.get("prerelease"), "auto")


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
